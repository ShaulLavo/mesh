package storage

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	MaxActiveAppsPerOwner = 32
	MaxActiveAppsGlobal   = 4096
	MaxUnsettledApps      = 16384
	maxAppJSONBytes       = 1 << 20
	appStatusActive       = "active"
	appStatusExpired      = "expired"
	appStatusDeleted      = "deleted"
)

var (
	// ErrAppCapacity reports that an app allocation exceeded live or unsettled limits.
	ErrAppCapacity = errors.New("storage: app capacity exceeded")
	// ErrAppCollision reports a label or hostname collision during allocation.
	ErrAppCollision = errors.New("storage: app label or hostname already reserved")
	// ErrAppConflict reports a generation, owner, or replay conflict.
	ErrAppConflict = errors.New("storage: app conflict")
	// ErrAppNotFound reports a missing app lifecycle row.
	ErrAppNotFound = errors.New("storage: app not found")
	// ErrAppWriterUnavailable reports that the caller marked this runtime unavailable.
	ErrAppWriterUnavailable = errors.New("storage: app writer unavailable")
	// ErrAppAmbiguousCommit reports a commit whose SQLite outcome is uncertain.
	ErrAppAmbiguousCommit = errors.New("storage: ambiguous app commit")
)

// AppLabelRow represents one permanent label reservation in app_registry_labels.
type AppLabelRow struct {
	Label       string
	OwnerID     string
	FinalStatus string
}

// AppRow represents one active or cleanup-pending app in app_registry_apps.
type AppRow struct {
	Label         string
	OwnerID       string
	Kind          string
	Status        string
	Ready         bool
	Revision      string
	Generation    uint64
	ExpiresAt     time.Time
	WorkspaceJSON json.RawMessage
}

// AppHostnameRow represents one permanently reserved hostname in app_registry_hostnames.
type AppHostnameRow struct {
	Hostname string
	OwnerID  string
	AppLabel string
	Active   bool
}

// AppOwnerReceipt represents the latest committed owner mutation receipt.
type AppOwnerReceipt struct {
	OwnerID    string
	Sequence   uint64
	RequestID  string
	BodyDigest string
	ResultJSON json.RawMessage
	ErrorText  string
}

// AppUploadRow represents one staged or completed upload in app_registry_uploads.
type AppUploadRow struct {
	UploadID     string
	OwnerID      string
	ExpiresAt    time.Time
	RecipeDigest string
	AppLabel     string
	StateJSON    json.RawMessage
}

// AppWriteOptions controls readiness checks and ambiguous-commit handling while
// holding the serialized SQLite app writer.
type AppWriteOptions struct {
	CheckReady  func() error
	OnAmbiguous func()
}

// Uint64ToBytes encodes an unsigned 64-bit counter in eight big-endian bytes.
func Uint64ToBytes(value uint64) []byte {
	var out [8]byte
	binary.BigEndian.PutUint64(out[:], value)
	return out[:]
}

// BytesToUint64 decodes an eight-byte big-endian unsigned integer.
func BytesToUint64(raw []byte) (uint64, error) {
	if len(raw) != 8 {
		return 0, fmt.Errorf("storage: expected 8-byte counter, got %d", len(raw))
	}
	return binary.BigEndian.Uint64(raw), nil
}

// SetAppCommitHookForTest installs a commit hook used only by tests to inject
// ambiguous SQLite commit errors.
func (s *Store) SetAppCommitHookForTest(hook func(context.Context, *sql.Tx) error) {
	s.appWriterMu.Lock()
	defer s.appWriterMu.Unlock()
	s.appCommitHook = hook
}

// WithAppWriteTx executes fn inside a FULL synchronous SQLite write transaction
// while holding the store's serialized app writer mutex. If tx.Commit fails,
// opts.OnAmbiguous runs before releasing the writer mutex and ErrAppAmbiguousCommit
// is wrapped into the returned error.
func (s *Store) WithAppWriteTx(ctx context.Context, opts AppWriteOptions, fn func(*sql.Tx) error) error {
	if ctx == nil {
		return errors.New("storage: nil app write context")
	}
	s.appWriterMu.Lock()
	defer s.appWriterMu.Unlock()
	if opts.CheckReady != nil {
		if err := opts.CheckReady(); err != nil {
			return fmt.Errorf("%w: %w", ErrAppWriterUnavailable, err)
		}
	}
	return s.runAppWriteLocked(ctx, opts, fn)
}

func (s *Store) runAppWriteLocked(ctx context.Context, opts AppWriteOptions, fn func(*sql.Tx) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("storage: app writer connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous = FULL"); err != nil {
		return fmt.Errorf("storage: app writer durability: %w", err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin app write transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Acquire the SQLite write lock up front so deferred upgrades cannot race.
	if _, err := tx.ExecContext(ctx, "UPDATE app_registry_import SET imported_at_ms = imported_at_ms WHERE 0"); err != nil {
		return fmt.Errorf("storage: acquire app write lock: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := s.commitAppTxLocked(ctx, tx); err != nil {
		if opts.OnAmbiguous != nil {
			opts.OnAmbiguous()
		}
		return fmt.Errorf("%w: %w", ErrAppAmbiguousCommit, err)
	}
	return nil
}

func (s *Store) commitAppTxLocked(ctx context.Context, tx *sql.Tx) error {
	if s.appCommitHook != nil {
		return s.appCommitHook(ctx, tx)
	}
	return commitTx(ctx, tx)
}

// SaveAppStateWithWriter persists a private_app_state blob (such as browser-auth-v1)
// under the shared serialized app writer so queued HTTP auth writes cannot race
// or overwrite a committed revocation after an ambiguous commit.
func (s *Store) SaveAppStateWithWriter(ctx context.Context, key string, data []byte, opts AppWriteOptions) error {
	if err := validateAppState(key, data); err != nil {
		return err
	}
	return s.WithAppWriteTx(ctx, opts, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, saveAppStateSQL, key, data); err != nil {
			return fmt.Errorf("storage: save app state %s: %w", key, err)
		}
		return nil
	})
}

// CommitBrowserAuthWithReceipt writes browser auth state and the owner's receipt
// atomically in one FULL synchronous transaction.
func (s *Store) CommitBrowserAuthWithReceipt(ctx context.Context, authKey string, authData []byte, receipt AppOwnerReceipt, opts AppWriteOptions) error {
	if err := validateAppState(authKey, authData); err != nil {
		return err
	}
	if err := validateOwnerReceipt(receipt); err != nil {
		return err
	}
	return s.WithAppWriteTx(ctx, opts, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, saveAppStateSQL, authKey, authData); err != nil {
			return fmt.Errorf("storage: save browser auth state: %w", err)
		}
		return UpsertOwnerReceiptTx(ctx, tx, receipt)
	})
}

// EnsureAppManagementHosts reserves management hostnames (app_label NULL) for ownerID.
func (s *Store) EnsureAppManagementHosts(ctx context.Context, hostnames []string, ownerID string) error {
	if err := ValidateCanonicalOwnerID(ownerID); err != nil {
		return err
	}
	if len(hostnames) == 0 || len(hostnames) > 8 {
		return errors.New("storage: management hostname count is outside 1..8")
	}
	for _, host := range hostnames {
		if err := ValidateStoredHostname(host); err != nil {
			return err
		}
	}
	return s.WithAppWriteTx(ctx, AppWriteOptions{}, func(tx *sql.Tx) error {
		for _, host := range hostnames {
			if err := reserveHostnameTx(ctx, tx, host, ownerID, ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// AllocateAppTx claims a new label, its active hostnames, its lifecycle row,
// optional upload binding, and optional owner receipt inside an existing write tx.
func AllocateAppTx(ctx context.Context, tx *sql.Tx, app AppRow, hostnames []string, upload *AppUploadRow, receipt *AppOwnerReceipt) error {
	if err := validateAllocationInputs(app, hostnames); err != nil {
		return err
	}
	if err := checkAppAllocationCapacityTx(ctx, tx, app.OwnerID); err != nil {
		return err
	}
	if err := claimAppLabelTx(ctx, tx, app.Label, app.OwnerID); err != nil {
		return err
	}
	for _, host := range hostnames {
		if err := reserveHostnameTx(ctx, tx, host, app.OwnerID, app.Label); err != nil {
			return err
		}
	}
	if err := insertAppRowTx(ctx, tx, app); err != nil {
		return err
	}
	return persistAllocationAttachmentsTx(ctx, tx, upload, receipt)
}

func validateAllocationInputs(app AppRow, hostnames []string) error {
	if err := validateAppRow(app); err != nil {
		return err
	}
	if app.Status != appStatusActive {
		return errors.New("storage: allocated app must start active")
	}
	if len(hostnames) == 0 || len(hostnames) > 8 {
		return errors.New("storage: allocated hostname count is outside 1..8")
	}
	for _, host := range hostnames {
		if err := ValidateStoredHostname(host); err != nil {
			return err
		}
	}
	return nil
}

func persistAllocationAttachmentsTx(ctx context.Context, tx *sql.Tx, upload *AppUploadRow, receipt *AppOwnerReceipt) error {
	if upload != nil {
		if err := UpsertAppUploadTx(ctx, tx, *upload); err != nil {
			return err
		}
	}
	if receipt != nil {
		return UpsertOwnerReceiptTx(ctx, tx, *receipt)
	}
	return nil
}

func checkAppAllocationCapacityTx(ctx context.Context, tx *sql.Tx, ownerID string) error {
	var ownerActive, globalActive, unsettled int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM app_registry_apps WHERE owner_id = ? AND status = 'active'", ownerID).Scan(&ownerActive); err != nil {
		return fmt.Errorf("storage: count owner active apps: %w", err)
	}
	if ownerActive >= MaxActiveAppsPerOwner {
		return ErrAppCapacity
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM app_registry_apps WHERE status = 'active'").Scan(&globalActive); err != nil {
		return fmt.Errorf("storage: count global active apps: %w", err)
	}
	if globalActive >= MaxActiveAppsGlobal {
		return ErrAppCapacity
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM app_registry_apps").Scan(&unsettled); err != nil {
		return fmt.Errorf("storage: count unsettled apps: %w", err)
	}
	if unsettled >= MaxUnsettledApps {
		return ErrAppCapacity
	}
	return nil
}

func claimAppLabelTx(ctx context.Context, tx *sql.Tx, label, ownerID string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_labels WHERE label = ?)", label).Scan(&exists); err != nil {
		return fmt.Errorf("storage: inspect app label %s: %w", label, err)
	}
	if exists {
		return ErrAppCollision
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO app_registry_labels (label, owner_id, final_status) VALUES (?, ?, NULL)", label, ownerID); err != nil {
		return fmt.Errorf("storage: claim app label %s: %w", label, err)
	}
	return nil
}

func reserveHostnameTx(ctx context.Context, tx *sql.Tx, hostname, ownerID, appLabel string) error {
	var currentOwner string
	var currentLabel sql.NullString
	var active int
	err := tx.QueryRowContext(ctx, "SELECT owner_id, app_label, active FROM app_registry_hostnames WHERE hostname = ?", hostname).Scan(&currentOwner, &currentLabel, &active)
	if err == nil {
		same := currentOwner == ownerID && active == 1 && currentLabel.String == appLabel && currentLabel.Valid == (appLabel != "")
		if !same {
			return ErrAppCollision
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("storage: inspect hostname %s: %w", hostname, err)
	}
	var nullableLabel any
	if appLabel != "" {
		nullableLabel = appLabel
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO app_registry_hostnames (hostname, owner_id, app_label, active) VALUES (?, ?, ?, 1)", hostname, ownerID, nullableLabel); err != nil {
		return fmt.Errorf("storage: reserve hostname %s: %w", hostname, err)
	}
	return nil
}

func insertAppRowTx(ctx context.Context, tx *sql.Tx, app AppRow) error {
	ready := 0
	if app.Ready {
		ready = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO app_registry_apps
		(label, owner_id, kind, status, ready, revision, generation, expires_at_ms, workspace_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		app.Label, app.OwnerID, app.Kind, app.Status, ready, app.Revision,
		Uint64ToBytes(app.Generation), app.ExpiresAt.UTC().UnixMilli(), string(app.WorkspaceJSON),
	)
	if err != nil {
		return fmt.Errorf("storage: insert app %s: %w", app.Label, err)
	}
	return nil
}

// UpdateAppRowTx replaces one app lifecycle row, checking expectedGeneration when non-zero.
func UpdateAppRowTx(ctx context.Context, tx *sql.Tx, app AppRow, expectedGeneration uint64) error {
	if err := validateAppRow(app); err != nil {
		return err
	}
	ready := 0
	if app.Ready {
		ready = 1
	}
	var result sql.Result
	var err error
	if expectedGeneration != 0 {
		result, err = tx.ExecContext(ctx, `UPDATE app_registry_apps
			SET kind = ?, status = ?, ready = ?, revision = ?, generation = ?, expires_at_ms = ?, workspace_json = ?
			WHERE label = ? AND owner_id = ? AND generation = ?`,
			app.Kind, app.Status, ready, app.Revision, Uint64ToBytes(app.Generation),
			app.ExpiresAt.UTC().UnixMilli(), string(app.WorkspaceJSON),
			app.Label, app.OwnerID, Uint64ToBytes(expectedGeneration),
		)
	} else {
		result, err = tx.ExecContext(ctx, `UPDATE app_registry_apps
			SET kind = ?, status = ?, ready = ?, revision = ?, generation = ?, expires_at_ms = ?, workspace_json = ?
			WHERE label = ? AND owner_id = ?`,
			app.Kind, app.Status, ready, app.Revision, Uint64ToBytes(app.Generation),
			app.ExpiresAt.UTC().UnixMilli(), string(app.WorkspaceJSON),
			app.Label, app.OwnerID,
		)
	}
	if err != nil {
		return fmt.Errorf("storage: update app %s: %w", app.Label, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: check updated app %s: %w", app.Label, err)
	}
	if rows != 1 {
		return ErrAppConflict
	}
	return nil
}

// TouchAppDeadline updates only one active app row and matching generation.
func (s *Store) TouchAppDeadline(ctx context.Context, label, ownerID string, generation uint64, expiresAt time.Time, opts AppWriteOptions) (bool, error) {
	if err := ValidateAppLabel(label); err != nil {
		return false, err
	}
	if err := ValidateCanonicalOwnerID(ownerID); err != nil {
		return false, err
	}
	var updated bool
	err := s.WithAppWriteTx(ctx, opts, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE app_registry_apps
			SET expires_at_ms = max(expires_at_ms, ?)
			WHERE label = ? AND owner_id = ? AND status = 'active' AND generation = ?`,
			expiresAt.UTC().UnixMilli(), label, ownerID, Uint64ToBytes(generation),
		)
		if err != nil {
			return fmt.Errorf("storage: touch app %s deadline: %w", label, err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("storage: check touched app %s: %w", label, err)
		}
		updated = rows == 1
		return nil
	})
	return updated, err
}

// RetireAppHostnamesTx retires the exact stored hostname rows for (label, ownerID)
// regardless of today's domain configuration. An empty set is already settled.
func RetireAppHostnamesTx(ctx context.Context, tx *sql.Tx, label, ownerID string) (int64, error) {
	if err := ValidateAppLabel(label); err != nil {
		return 0, err
	}
	if err := ValidateCanonicalOwnerID(ownerID); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE app_registry_hostnames
		SET active = 0
		WHERE app_label = ? AND owner_id = ? AND active = 1`,
		label, ownerID,
	)
	if err != nil {
		return 0, fmt.Errorf("storage: retire hostnames for %s: %w", label, err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("storage: inspect retired hostnames for %s: %w", label, err)
	}
	return changed, nil
}

// CompleteAppCleanupTx records terminal label status and drops the lifecycle row
// from app_registry_apps while leaving the permanent label and retired hostnames intact.
func CompleteAppCleanupTx(ctx context.Context, tx *sql.Tx, label, ownerID, finalStatus string, receipt *AppOwnerReceipt) error {
	if err := ValidateAppLabel(label); err != nil {
		return err
	}
	if err := ValidateCanonicalOwnerID(ownerID); err != nil {
		return err
	}
	if finalStatus != appStatusExpired && finalStatus != appStatusDeleted {
		return fmt.Errorf("storage: invalid terminal app status %q", finalStatus)
	}
	if _, err := RetireAppHostnamesTx(ctx, tx, label, ownerID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE app_registry_labels
		SET final_status = ?
		WHERE label = ? AND owner_id = ? AND (final_status IS NULL OR final_status = ?)`,
		finalStatus, label, ownerID, finalStatus,
	)
	if err != nil {
		return fmt.Errorf("storage: finalize label %s: %w", label, err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: inspect finalized label %s: %w", label, err)
	}
	if changed != 1 {
		return ErrAppConflict
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM app_registry_apps WHERE label = ? AND owner_id = ? AND status != 'active'", label, ownerID); err != nil {
		return fmt.Errorf("storage: drop completed app %s: %w", label, err)
	}
	if receipt != nil {
		return UpsertOwnerReceiptTx(ctx, tx, *receipt)
	}
	return nil
}

// UpsertOwnerReceiptTx writes one owner's latest committed sequence and receipt.
func UpsertOwnerReceiptTx(ctx context.Context, tx *sql.Tx, receipt AppOwnerReceipt) error {
	if err := validateOwnerReceipt(receipt); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO app_registry_owner_receipts
		(owner_id, sequence, request_id, body_digest, result_json, error_text)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(owner_id) DO UPDATE SET
			sequence = excluded.sequence,
			request_id = excluded.request_id,
			body_digest = excluded.body_digest,
			result_json = excluded.result_json,
			error_text = excluded.error_text`,
		receipt.OwnerID, Uint64ToBytes(receipt.Sequence), receipt.RequestID,
		receipt.BodyDigest, string(receipt.ResultJSON), receipt.ErrorText,
	)
	if err != nil {
		return fmt.Errorf("storage: save owner receipt: %w", err)
	}
	return nil
}

// GetOwnerReceiptTx reads an owner's latest receipt inside a transaction.
func GetOwnerReceiptTx(ctx context.Context, tx *sql.Tx, ownerID string) (AppOwnerReceipt, bool, error) {
	if err := ValidateCanonicalOwnerID(ownerID); err != nil {
		return AppOwnerReceipt{}, false, err
	}
	return scanOwnerReceipt(tx.QueryRowContext(ctx,
		"SELECT owner_id, sequence, request_id, body_digest, result_json, error_text FROM app_registry_owner_receipts WHERE owner_id = ?",
		ownerID,
	))
}

// GetOwnerReceipt reads an owner's latest receipt.
func (s *Store) GetOwnerReceipt(ctx context.Context, ownerID string) (AppOwnerReceipt, bool, error) {
	if err := ValidateCanonicalOwnerID(ownerID); err != nil {
		return AppOwnerReceipt{}, false, err
	}
	return scanOwnerReceipt(s.db.QueryRowContext(ctx,
		"SELECT owner_id, sequence, request_id, body_digest, result_json, error_text FROM app_registry_owner_receipts WHERE owner_id = ?",
		ownerID,
	))
}

func scanOwnerReceipt(row *sql.Row) (AppOwnerReceipt, bool, error) {
	var out AppOwnerReceipt
	var seqBytes []byte
	var resultText string
	err := row.Scan(&out.OwnerID, &seqBytes, &out.RequestID, &out.BodyDigest, &resultText, &out.ErrorText)
	if errors.Is(err, sql.ErrNoRows) {
		return AppOwnerReceipt{}, false, nil
	}
	if err != nil {
		return AppOwnerReceipt{}, false, fmt.Errorf("storage: scan owner receipt: %w", err)
	}
	seq, err := BytesToUint64(seqBytes)
	if err != nil {
		return AppOwnerReceipt{}, false, err
	}
	out.Sequence = seq
	out.ResultJSON = json.RawMessage(resultText)
	return out, true, nil
}

// UpsertAppUploadTx inserts or updates an upload row. One upload ID binds at most one label.
func UpsertAppUploadTx(ctx context.Context, tx *sql.Tx, upload AppUploadRow) error {
	if err := validateAppUpload(upload); err != nil {
		return err
	}
	var existingOwner string
	var existingLabel sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT owner_id, app_label FROM app_registry_uploads WHERE upload_id = ?", upload.UploadID).Scan(&existingOwner, &existingLabel)
	if err == nil {
		if existingOwner != upload.OwnerID {
			return ErrAppConflict
		}
		if existingLabel.Valid && upload.AppLabel != "" && existingLabel.String != upload.AppLabel {
			return ErrAppConflict
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("storage: inspect upload %s: %w", upload.UploadID, err)
	}
	var nullableLabel any
	if upload.AppLabel != "" {
		nullableLabel = upload.AppLabel
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO app_registry_uploads
		(upload_id, owner_id, expires_at_ms, recipe_digest, app_label, state_json)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(upload_id) DO UPDATE SET
			expires_at_ms = excluded.expires_at_ms,
			recipe_digest = excluded.recipe_digest,
			app_label = COALESCE(app_registry_uploads.app_label, excluded.app_label),
			state_json = excluded.state_json`,
		upload.UploadID, upload.OwnerID, upload.ExpiresAt.UTC().UnixMilli(),
		upload.RecipeDigest, nullableLabel, string(upload.StateJSON),
	)
	if err != nil {
		return fmt.Errorf("storage: save upload %s: %w", upload.UploadID, err)
	}
	return nil
}

// GetAppUpload reads one upload row.
func (s *Store) GetAppUpload(ctx context.Context, uploadID string) (AppUploadRow, bool, error) {
	return scanAppUpload(s.db.QueryRowContext(ctx,
		"SELECT upload_id, owner_id, expires_at_ms, recipe_digest, app_label, state_json FROM app_registry_uploads WHERE upload_id = ?",
		uploadID,
	))
}

func queryAppRegistryRows[T any](ctx context.Context, db *sql.DB, query, label string, scan func(*sql.Rows) (T, error)) ([]T, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("storage: list %s: %w", label, err)
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate %s: %w", label, err)
	}
	return out, nil
}

// ListAppUploads returns all stored upload rows.
func (s *Store) ListAppUploads(ctx context.Context) ([]AppUploadRow, error) {
	return queryAppRegistryRows(ctx, s.db,
		"SELECT upload_id, owner_id, expires_at_ms, recipe_digest, app_label, state_json FROM app_registry_uploads ORDER BY upload_id",
		"app uploads", scanAppUploadRow,
	)
}

// DeleteAppUploadTx removes one upload row by ID.
func DeleteAppUploadTx(ctx context.Context, tx *sql.Tx, uploadID string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM app_registry_uploads WHERE upload_id = ?", uploadID); err != nil {
		return fmt.Errorf("storage: delete upload %s: %w", uploadID, err)
	}
	return nil
}

func scanAppUpload(row *sql.Row) (AppUploadRow, bool, error) {
	var out AppUploadRow
	var expiresMS int64
	var label sql.NullString
	var stateText string
	err := row.Scan(&out.UploadID, &out.OwnerID, &expiresMS, &out.RecipeDigest, &label, &stateText)
	if errors.Is(err, sql.ErrNoRows) {
		return AppUploadRow{}, false, nil
	}
	if err != nil {
		return AppUploadRow{}, false, fmt.Errorf("storage: scan upload: %w", err)
	}
	out.ExpiresAt = time.UnixMilli(expiresMS).UTC()
	out.AppLabel = label.String
	out.StateJSON = json.RawMessage(stateText)
	return out, true, nil
}

func scanAppUploadRow(rows *sql.Rows) (AppUploadRow, error) {
	var out AppUploadRow
	var expiresMS int64
	var label sql.NullString
	var stateText string
	if err := rows.Scan(&out.UploadID, &out.OwnerID, &expiresMS, &out.RecipeDigest, &label, &stateText); err != nil {
		return AppUploadRow{}, fmt.Errorf("storage: scan upload row: %w", err)
	}
	out.ExpiresAt = time.UnixMilli(expiresMS).UTC()
	out.AppLabel = label.String
	out.StateJSON = json.RawMessage(stateText)
	return out, nil
}

// GetApp returns one lifecycle row by label.
func (s *Store) GetApp(ctx context.Context, label string) (AppRow, bool, error) {
	return scanAppRow(s.db.QueryRowContext(ctx,
		`SELECT label, owner_id, kind, status, ready, revision, generation, expires_at_ms, workspace_json
		FROM app_registry_apps WHERE label = ?`, label,
	))
}

// ListApps returns every active or cleanup-pending lifecycle row.
func (s *Store) ListApps(ctx context.Context) ([]AppRow, error) {
	return queryAppRegistryRows(ctx, s.db,
		`SELECT label, owner_id, kind, status, ready, revision, generation, expires_at_ms, workspace_json
		FROM app_registry_apps ORDER BY label`,
		"apps", scanAppRows,
	)
}

// ListDueAppLabels returns labels of active apps whose deadline is at or before now.
func (s *Store) ListDueAppLabels(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT label FROM app_registry_apps WHERE status = 'active' AND expires_at_ms <= ? ORDER BY expires_at_ms, label",
		now.UTC().UnixMilli(),
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list due apps: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var labels []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, fmt.Errorf("storage: scan due app label: %w", err)
		}
		labels = append(labels, label)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate due app labels: %w", err)
	}
	return labels, nil
}

// AppLabelExists reports whether label is permanently reserved.
func (s *Store) AppLabelExists(ctx context.Context, label string) (bool, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_labels WHERE label = ?)", label).Scan(&exists); err != nil {
		return false, fmt.Errorf("storage: inspect label %s: %w", label, err)
	}
	return exists, nil
}

// GetAppLabel returns one label row.
func (s *Store) GetAppLabel(ctx context.Context, label string) (AppLabelRow, bool, error) {
	var out AppLabelRow
	var owner, finalStatus sql.NullString
	err := s.db.QueryRowContext(ctx, "SELECT label, owner_id, final_status FROM app_registry_labels WHERE label = ?", label).Scan(&out.Label, &owner, &finalStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return AppLabelRow{}, false, nil
	}
	if err != nil {
		return AppLabelRow{}, false, fmt.Errorf("storage: get label %s: %w", label, err)
	}
	out.OwnerID = owner.String
	out.FinalStatus = finalStatus.String
	return out, true, nil
}

// AppHostnameExists reports whether hostname is permanently reserved.
func (s *Store) AppHostnameExists(ctx context.Context, hostname string) (bool, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_hostnames WHERE hostname = ?)", hostname).Scan(&exists); err != nil {
		return false, fmt.Errorf("storage: inspect hostname %s: %w", hostname, err)
	}
	return exists, nil
}

// ListAppHostnames returns all stored hostname rows for one app label.
func (s *Store) ListAppHostnames(ctx context.Context, label string) ([]AppHostnameRow, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT hostname, owner_id, app_label, active FROM app_registry_hostnames WHERE app_label = ? ORDER BY hostname",
		label,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list app hostnames: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AppHostnameRow
	for rows.Next() {
		var item AppHostnameRow
		var appLabel sql.NullString
		var active int
		if err := rows.Scan(&item.Hostname, &item.OwnerID, &appLabel, &active); err != nil {
			return nil, fmt.Errorf("storage: scan app hostname: %w", err)
		}
		item.AppLabel = appLabel.String
		item.Active = active == 1
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate app hostnames: %w", err)
	}
	return out, nil
}

// CountLiveApps returns the number of unsettled lifecycle rows in app_registry_apps.
func (s *Store) CountLiveApps(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM app_registry_apps").Scan(&count); err != nil {
		return 0, fmt.Errorf("storage: count live apps: %w", err)
	}
	return count, nil
}

func scanAppRow(row *sql.Row) (AppRow, bool, error) {
	var out AppRow
	var ready int
	var genBytes []byte
	var expiresMS int64
	var workspaceText string
	err := row.Scan(&out.Label, &out.OwnerID, &out.Kind, &out.Status, &ready, &out.Revision, &genBytes, &expiresMS, &workspaceText)
	if errors.Is(err, sql.ErrNoRows) {
		return AppRow{}, false, nil
	}
	if err != nil {
		return AppRow{}, false, fmt.Errorf("storage: scan app row: %w", err)
	}
	gen, err := BytesToUint64(genBytes)
	if err != nil {
		return AppRow{}, false, err
	}
	out.Ready = ready == 1
	out.Generation = gen
	out.ExpiresAt = time.UnixMilli(expiresMS).UTC()
	out.WorkspaceJSON = json.RawMessage(workspaceText)
	return out, true, nil
}

func scanAppRows(rows *sql.Rows) (AppRow, error) {
	var out AppRow
	var ready int
	var genBytes []byte
	var expiresMS int64
	var workspaceText string
	if err := rows.Scan(&out.Label, &out.OwnerID, &out.Kind, &out.Status, &ready, &out.Revision, &genBytes, &expiresMS, &workspaceText); err != nil {
		return AppRow{}, fmt.Errorf("storage: scan app row: %w", err)
	}
	gen, err := BytesToUint64(genBytes)
	if err != nil {
		return AppRow{}, err
	}
	out.Ready = ready == 1
	out.Generation = gen
	out.ExpiresAt = time.UnixMilli(expiresMS).UTC()
	out.WorkspaceJSON = json.RawMessage(workspaceText)
	return out, nil
}

// ValidateCanonicalOwnerID verifies a canonical base64url Ed25519 identity.
func ValidateCanonicalOwnerID(ownerID string) error {
	decoded, err := base64.RawURLEncoding.DecodeString(ownerID)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != ownerID {
		return errors.New("storage: app owner must be a canonical Ed25519 identity")
	}
	return nil
}

// ValidateAppLabel verifies a canonical DNS label for an app row.
func ValidateAppLabel(label string) error {
	if len(label) < 1 || len(label) > 63 || label != strings.ToLower(label) {
		return fmt.Errorf("storage: invalid app label %q", label)
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return fmt.Errorf("storage: invalid app label %q", label)
	}
	for _, ch := range label {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			continue
		}
		return fmt.Errorf("storage: invalid app label %q", label)
	}
	return nil
}

// ValidateStoredHostname checks canonical DNS hostname syntax independently of
// today's configured deployment domains so historical names remain valid forever.
func ValidateStoredHostname(hostname string) error {
	if len(hostname) < 3 || len(hostname) > 253 || hostname != strings.ToLower(hostname) {
		return fmt.Errorf("storage: invalid hostname %q", hostname)
	}
	if strings.HasPrefix(hostname, ".") || strings.HasSuffix(hostname, ".") || !strings.Contains(hostname, ".") {
		return fmt.Errorf("storage: invalid hostname %q", hostname)
	}
	for _, label := range strings.Split(hostname, ".") {
		if err := ValidateAppLabel(label); err != nil {
			return fmt.Errorf("storage: invalid hostname %q: %w", hostname, err)
		}
	}
	return nil
}

func validateAppRow(app AppRow) error {
	if err := ValidateAppLabel(app.Label); err != nil {
		return err
	}
	if err := ValidateCanonicalOwnerID(app.OwnerID); err != nil {
		return err
	}
	if app.Kind != "static" && app.Kind != "server" {
		return fmt.Errorf("storage: invalid app kind %q", app.Kind)
	}
	if app.Status != appStatusActive && app.Status != appStatusExpired && app.Status != appStatusDeleted {
		return fmt.Errorf("storage: invalid app status %q", app.Status)
	}
	if app.Status != appStatusActive && app.Ready {
		return errors.New("storage: inactive app cannot be ready")
	}
	if len(app.Revision) > 128 {
		return errors.New("storage: app revision exceeds 128 bytes")
	}
	if len(app.WorkspaceJSON) == 0 || len(app.WorkspaceJSON) > maxAppJSONBytes || !json.Valid(app.WorkspaceJSON) {
		return errors.New("storage: app workspace payload must be valid JSON")
	}
	return nil
}

func validateOwnerReceipt(receipt AppOwnerReceipt) error {
	if err := ValidateCanonicalOwnerID(receipt.OwnerID); err != nil {
		return err
	}
	if len(receipt.RequestID) > 128 || len(receipt.BodyDigest) > 128 {
		return errors.New("storage: owner receipt metadata exceeds bounds")
	}
	if len(receipt.ResultJSON) == 0 || len(receipt.ResultJSON) > maxAppJSONBytes || !json.Valid(receipt.ResultJSON) {
		return errors.New("storage: owner receipt result must be valid JSON")
	}
	return nil
}

func validateAppUpload(upload AppUploadRow) error {
	if len(upload.UploadID) < 1 || len(upload.UploadID) > 128 {
		return errors.New("storage: invalid upload ID")
	}
	if err := ValidateCanonicalOwnerID(upload.OwnerID); err != nil {
		return err
	}
	if len(upload.RecipeDigest) > 128 {
		return errors.New("storage: upload recipe digest exceeds 128 bytes")
	}
	if upload.AppLabel != "" {
		if err := ValidateAppLabel(upload.AppLabel); err != nil {
			return err
		}
	}
	if len(upload.StateJSON) == 0 || len(upload.StateJSON) > maxAppJSONBytes || !json.Valid(upload.StateJSON) {
		return errors.New("storage: upload state must be valid JSON")
	}
	return nil
}
