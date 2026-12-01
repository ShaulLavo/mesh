package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// LegacyAppWorker describes one worker claim recorded by the pre-cutover origin.
type LegacyAppWorker struct {
	AppID string
	ID    string
	Label string
	Token string
	Ended bool
}

// LegacyAppImportOptions configures the one-time cutover import under daemon.lock.
type LegacyAppImportOptions struct {
	LocalOwner string
	Domains    []string
	Now        time.Time
}

// LegacyAppImportSummary records what the one-time cutover import verified and committed.
type LegacyAppImportSummary struct {
	AlreadyImported bool `json:"alreadyImported,omitempty"`
	Labels          int  `json:"labels"`
	Apps            int  `json:"apps"`
	Hostnames       int  `json:"hostnames"`
	OwnerReceipts   int  `json:"ownerReceipts"`
	Uploads         int  `json:"uploads"`
	ExpiredOnImport int  `json:"expiredOnImport"`
	OrphanHostnames int  `json:"orphanHostnames"`
}

type legacyEdgeState struct {
	Apps   map[string]legacyEdgeRecord `json:"apps"`
	Owners map[string]legacyOwnerState `json:"owners"`
}

type legacyEdgeRecord struct {
	Revision   string    `json:"revision,omitempty"`
	ID         string    `json:"id"`
	Owner      string    `json:"owner"`
	Kind       string    `json:"kind"`
	Status     string    `json:"status"`
	Cleanup    string    `json:"cleanup"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Generation uint64    `json:"generation"`
	Ready      bool      `json:"ready"`
	LeaseUntil time.Time `json:"leaseUntil,omitempty"`
}

type legacyOwnerState struct {
	Sequence uint64          `json:"sequence"`
	ID       string          `json:"id"`
	Digest   string          `json:"digest"`
	Result   json.RawMessage `json:"result"`
	Error    string          `json:"error,omitempty"`
}

type legacyOriginState struct {
	Launched map[string][]legacyLaunchedWorker `json:"launched,omitempty"`
	Receipts map[string]legacyCreateReceipt    `json:"receipts"`
	Apps     map[string]legacyOriginApp        `json:"apps"`
	Uploads  map[string]legacyOriginUpload     `json:"uploads"`
	Pending  json.RawMessage                   `json:"pending,omitempty"`
	Failures map[string]json.RawMessage        `json:"failures,omitempty"`
}

type legacyLaunchedWorker struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Token string `json:"token,omitempty"`
	Gen   uint64 `json:"gen"`
	Ended bool   `json:"ended,omitempty"`
}

type legacyCreateReceipt struct {
	Record legacyEdgeRecord `json:"record"`
	Digest string           `json:"digest"`
}

type legacyOriginApp struct {
	MaxBytes  int64            `json:"maxBytes,omitempty"`
	Commit    json.RawMessage  `json:"commit,omitempty"`
	Candidate json.RawMessage  `json:"candidate,omitempty"`
	Record    legacyEdgeRecord `json:"record"`
	Root      string           `json:"root"`
	Command   string           `json:"command,omitempty"`
	Port      int              `json:"port,omitempty"`
	Env       []string         `json:"env,omitempty"`
	Session   string           `json:"session,omitempty"`
	Phase     string           `json:"phase"`
}

type legacyOriginUpload struct {
	MaxBytes  int64     `json:"maxBytes,omitempty"`
	ID        string    `json:"id"`
	Size      int64     `json:"size"`
	ExpiresAt time.Time `json:"expiresAt"`
	Digest    string    `json:"digest,omitempty"`
}

type legacyAppNameRow struct {
	hostname string
	ownerID  string
	active   bool
}

type importedWorkspace struct {
	MaxBytes  int64           `json:"maxBytes,omitempty"`
	Root      string          `json:"root,omitempty"`
	Command   string          `json:"command,omitempty"`
	Port      int             `json:"port,omitempty"`
	Env       []string        `json:"env,omitempty"`
	Phase     string          `json:"phase,omitempty"`
	Commit    json.RawMessage `json:"commit,omitempty"`
	Candidate json.RawMessage `json:"candidate,omitempty"`
	Failure   json.RawMessage `json:"failure,omitempty"`
}

type importedUploadState struct {
	MaxBytes  int64           `json:"maxBytes,omitempty"`
	Size      int64           `json:"size,omitempty"`
	Completed bool            `json:"completed,omitempty"`
	Record    json.RawMessage `json:"record,omitempty"`
}

// AppRegistryImported reports whether the one-time cutover import has committed.
func (s *Store) AppRegistryImported(ctx context.Context) (bool, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_import WHERE id = 1)").Scan(&exists); err != nil {
		return false, fmt.Errorf("storage: inspect app import marker: %w", err)
	}
	return exists, nil
}

// ValidateLegacyAppImport validates all one-time cutover preconditions (settled
// pending envelopes, remote-origin drains, hostname/owner conflict checks, and
// legacy JSON integrity) without mutating SQLite, and returns the exact legacy
// worker claims recorded in apps.origin.
func (s *Store) ValidateLegacyAppImport(ctx context.Context, opts LegacyAppImportOptions) ([]LegacyAppWorker, bool, error) {
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	}
	if opts.LocalOwner != "" {
		if err := ValidateCanonicalOwnerID(opts.LocalOwner); err != nil {
			return nil, false, err
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, fmt.Errorf("storage: begin legacy import validation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var already bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_import WHERE id = 1)").Scan(&already); err != nil {
		return nil, false, fmt.Errorf("storage: check import marker: %w", err)
	}
	if already {
		return nil, true, nil
	}
	plan, err := buildLegacyImportPlan(ctx, tx, opts)
	if err != nil {
		return nil, false, err
	}
	return plan.workers, false, nil
}

// InspectLegacyAppWorkers returns legacy worker claims from apps.origin before
// cutover so the daemon can stop only verified legacy app workers and leave
// personal sessions untouched.
func (s *Store) InspectLegacyAppWorkers(ctx context.Context) ([]LegacyAppWorker, error) {
	imported, err := s.AppRegistryImported(ctx)
	if err != nil || imported {
		return nil, err
	}
	raw, err := s.LoadAppState(ctx, "apps.origin")
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var origin legacyOriginState
	if err := json.Unmarshal(raw, &origin); err != nil {
		return nil, fmt.Errorf("storage: decode legacy apps.origin workers: %w", err)
	}
	return collectLegacyAppWorkers(origin), nil
}

func collectLegacyAppWorkers(origin legacyOriginState) []LegacyAppWorker {
	var workers []LegacyAppWorker
	for appID, claims := range origin.Launched {
		for _, claim := range claims {
			workers = append(workers, LegacyAppWorker{
				AppID: appID,
				ID:    claim.ID,
				Label: claim.Label,
				Token: claim.Token,
				Ended: claim.Ended,
			})
		}
	}
	sort.Slice(workers, func(i, j int) bool {
		if workers[i].AppID != workers[j].AppID {
			return workers[i].AppID < workers[j].AppID
		}
		return workers[i].ID < workers[j].ID
	})
	return workers
}

// ImportLegacyAppState performs the one-time cutover from apps.edge, apps.origin,
// and app_names into the typed app_registry_* tables inside one FULL synchronous
// transaction, verifies readback, commits the singleton marker, deletes legacy
// app keys, and drops app_names atomically.
func (s *Store) ImportLegacyAppState(ctx context.Context, opts LegacyAppImportOptions) (LegacyAppImportSummary, error) {
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	}
	if opts.LocalOwner != "" {
		if err := ValidateCanonicalOwnerID(opts.LocalOwner); err != nil {
			return LegacyAppImportSummary{}, err
		}
	}
	var summary LegacyAppImportSummary
	err := s.WithAppWriteTx(ctx, AppWriteOptions{}, func(tx *sql.Tx) error {
		var already bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_import WHERE id = 1)").Scan(&already); err != nil {
			return fmt.Errorf("storage: check import marker: %w", err)
		}
		if already {
			summary.AlreadyImported = true
			return nil
		}
		plan, err := buildLegacyImportPlan(ctx, tx, opts)
		if err != nil {
			return err
		}
		if err := applyLegacyImportPlan(ctx, tx, plan); err != nil {
			return err
		}
		if err := verifyLegacyImportReadback(ctx, tx, plan); err != nil {
			return err
		}
		summary = plan.summary
		return finalizeLegacyImportTx(ctx, tx, opts.Now, summary)
	})
	return summary, err
}

type legacyImportPlan struct {
	labels    map[string]AppLabelRow
	apps      map[string]AppRow
	hostnames map[string]AppHostnameRow
	receipts  map[string]AppOwnerReceipt
	uploads   map[string]AppUploadRow
	workers   []LegacyAppWorker
	summary   LegacyAppImportSummary
}

func buildLegacyImportPlan(ctx context.Context, tx *sql.Tx, opts LegacyAppImportOptions) (*legacyImportPlan, error) {
	edge, origin, err := loadLegacyJSONStateTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if len(origin.Pending) > 0 && string(bytes.TrimSpace(origin.Pending)) != "null" {
		return nil, errors.New("storage: settle pending signed app envelope before cutover")
	}
	legacyNames, err := loadLegacyAppNamesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	plan := &legacyImportPlan{
		labels:    make(map[string]AppLabelRow),
		apps:      make(map[string]AppRow),
		hostnames: make(map[string]AppHostnameRow),
		receipts:  make(map[string]AppOwnerReceipt),
		uploads:   make(map[string]AppUploadRow),
		workers:   collectLegacyAppWorkers(origin),
	}
	if err := planLegacyApps(plan, edge, origin, opts); err != nil {
		return nil, err
	}
	if err := planLegacyHostnames(plan, legacyNames, opts); err != nil {
		return nil, err
	}
	if err := planLegacyReceipts(plan, edge); err != nil {
		return nil, err
	}
	if err := planLegacyUploads(plan, origin, opts); err != nil {
		return nil, err
	}
	if err := validateLegacyImportPlan(ctx, tx, plan); err != nil {
		return nil, err
	}
	plan.summary.Labels = len(plan.labels)
	plan.summary.Apps = len(plan.apps)
	plan.summary.Hostnames = len(plan.hostnames)
	plan.summary.OwnerReceipts = len(plan.receipts)
	plan.summary.Uploads = len(plan.uploads)
	return plan, nil
}

func validateLegacyImportPlan(ctx context.Context, tx *sql.Tx, plan *legacyImportPlan) error {
	if err := validateLegacyPlanLabels(ctx, tx, plan.labels); err != nil {
		return err
	}
	if err := validateLegacyPlanApps(ctx, tx, plan); err != nil {
		return err
	}
	if err := validateLegacyPlanHostnames(ctx, tx, plan); err != nil {
		return err
	}
	for _, receipt := range plan.receipts {
		if err := validateOwnerReceipt(receipt); err != nil {
			return fmt.Errorf("storage: validate legacy receipt %s: %w", receipt.OwnerID, err)
		}
	}
	return validateLegacyPlanUploads(ctx, tx, plan)
}

func validateLegacyPlanLabels(ctx context.Context, tx *sql.Tx, labels map[string]AppLabelRow) error {
	for _, label := range labels {
		if err := ValidateAppLabel(label.Label); err != nil {
			return fmt.Errorf("storage: validate legacy label %q: %w", label.Label, err)
		}
		if label.OwnerID != "" {
			if err := ValidateCanonicalOwnerID(label.OwnerID); err != nil {
				return fmt.Errorf("storage: validate legacy label owner %s: %w", label.Label, err)
			}
		}
		if label.FinalStatus != "" && label.FinalStatus != "expired" && label.FinalStatus != "deleted" {
			return fmt.Errorf("storage: invalid legacy label final status %q for %s", label.FinalStatus, label.Label)
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_labels WHERE label = ?)", label.Label).Scan(&exists); err != nil {
			return fmt.Errorf("storage: check existing label %s: %w", label.Label, err)
		}
		if exists {
			return fmt.Errorf("storage: legacy label %s conflicts with existing app_registry_labels row", label.Label)
		}
	}
	return nil
}

func validateLegacyPlanApps(ctx context.Context, tx *sql.Tx, plan *legacyImportPlan) error {
	for _, app := range plan.apps {
		if err := validateAppRow(app); err != nil {
			return fmt.Errorf("storage: validate legacy app %s: %w", app.Label, err)
		}
		lbl, ok := plan.labels[app.Label]
		if !ok || lbl.OwnerID != app.OwnerID {
			return fmt.Errorf("storage: legacy app %s missing owner-qualified label claim", app.Label)
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_apps WHERE label = ?)", app.Label).Scan(&exists); err != nil {
			return fmt.Errorf("storage: check existing app %s: %w", app.Label, err)
		}
		if exists {
			return fmt.Errorf("storage: legacy app %s conflicts with existing app_registry_apps row", app.Label)
		}
	}
	return nil
}

func validateLegacyPlanHostnames(ctx context.Context, tx *sql.Tx, plan *legacyImportPlan) error {
	for _, host := range plan.hostnames {
		if err := ValidateStoredHostname(host.Hostname); err != nil {
			return fmt.Errorf("storage: validate legacy hostname %q: %w", host.Hostname, err)
		}
		if err := ValidateCanonicalOwnerID(host.OwnerID); err != nil {
			return fmt.Errorf("storage: validate legacy hostname owner %s: %w", host.Hostname, err)
		}
		if host.AppLabel != "" {
			lbl, ok := plan.labels[host.AppLabel]
			if !ok || lbl.OwnerID != host.OwnerID {
				return fmt.Errorf("storage: legacy hostname %s references unowned label %s", host.Hostname, host.AppLabel)
			}
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_hostnames WHERE hostname = ?)", host.Hostname).Scan(&exists); err != nil {
			return fmt.Errorf("storage: check existing hostname %s: %w", host.Hostname, err)
		}
		if exists {
			return fmt.Errorf("storage: legacy hostname %s conflicts with existing app_registry_hostnames row", host.Hostname)
		}
	}
	return nil
}

func validateLegacyPlanUploads(ctx context.Context, tx *sql.Tx, plan *legacyImportPlan) error {
	for _, upload := range plan.uploads {
		if err := validateAppUpload(upload); err != nil {
			return fmt.Errorf("storage: validate legacy upload %q: %w", upload.UploadID, err)
		}
		if upload.AppLabel != "" {
			lbl, ok := plan.labels[upload.AppLabel]
			if !ok || lbl.OwnerID != upload.OwnerID {
				return fmt.Errorf("storage: legacy upload %s references unowned label %s", upload.UploadID, upload.AppLabel)
			}
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_registry_uploads WHERE upload_id = ?)", upload.UploadID).Scan(&exists); err != nil {
			return fmt.Errorf("storage: check existing upload %s: %w", upload.UploadID, err)
		}
		if exists {
			return fmt.Errorf("storage: legacy upload %s conflicts with existing app_registry_uploads row", upload.UploadID)
		}
	}
	return nil
}

func loadLegacyJSONStateTx(ctx context.Context, tx *sql.Tx) (legacyEdgeState, legacyOriginState, error) {
	var edge legacyEdgeState
	var origin legacyOriginState
	edgeRaw, err := loadPrivateAppStateTx(ctx, tx, "apps.edge")
	if err != nil {
		return edge, origin, err
	}
	if len(edgeRaw) > 0 {
		if err := json.Unmarshal(edgeRaw, &edge); err != nil {
			return edge, origin, fmt.Errorf("storage: decode legacy apps.edge: %w", err)
		}
	}
	originRaw, err := loadPrivateAppStateTx(ctx, tx, "apps.origin")
	if err != nil {
		return edge, origin, err
	}
	if len(originRaw) > 0 {
		if err := json.Unmarshal(originRaw, &origin); err != nil {
			return edge, origin, fmt.Errorf("storage: decode legacy apps.origin: %w", err)
		}
	}
	return edge, origin, nil
}

func loadPrivateAppStateTx(ctx context.Context, tx *sql.Tx, key string) ([]byte, error) {
	var data []byte
	err := tx.QueryRowContext(ctx, "SELECT data FROM private_app_state WHERE key = ?", key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: load legacy state %s: %w", key, err)
	}
	return data, nil
}

func loadLegacyAppNamesTx(ctx context.Context, tx *sql.Tx) ([]legacyAppNameRow, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'app_names')").Scan(&exists); err != nil {
		return nil, fmt.Errorf("storage: check legacy app_names table: %w", err)
	}
	if !exists {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT hostname, owner_id, active FROM app_names ORDER BY hostname")
	if err != nil {
		return nil, fmt.Errorf("storage: read legacy app_names: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []legacyAppNameRow
	for rows.Next() {
		var row legacyAppNameRow
		var active int
		if err := rows.Scan(&row.hostname, &row.ownerID, &active); err != nil {
			return nil, fmt.Errorf("storage: scan legacy app_name: %w", err)
		}
		row.active = active == 1
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate legacy app_names: %w", err)
	}
	return out, nil
}

func planLegacyApps(plan *legacyImportPlan, edge legacyEdgeState, origin legacyOriginState, opts LegacyAppImportOptions) error {
	for id, record := range edge.Apps {
		if err := planOneLegacyApp(plan, id, record, origin, opts); err != nil {
			return err
		}
	}
	for id, local := range origin.Apps {
		if _, seen := edge.Apps[id]; seen {
			continue
		}
		if err := planOneLegacyApp(plan, id, local.Record, origin, opts); err != nil {
			return err
		}
	}
	return nil
}

func planOneLegacyApp(plan *legacyImportPlan, id string, record legacyEdgeRecord, origin legacyOriginState, opts LegacyAppImportOptions) error {
	if err := validateLegacyAppRecord(id, record); err != nil {
		return err
	}
	if record.Status == appStatusActive && !opts.Now.Before(record.ExpiresAt) {
		record.Status = appStatusExpired
		record.Ready = false
		record.Generation++
		record.Cleanup = "pending"
		plan.summary.ExpiredOnImport++
	}
	if record.Cleanup == "complete" {
		return planCompletedLegacyApp(plan, id, record)
	}
	wsJSON, err := buildLegacyWorkspaceJSON(id, record, origin, opts)
	if err != nil {
		return err
	}
	kind := record.Kind
	if kind == "" {
		kind = "static"
	}
	plan.labels[id] = AppLabelRow{Label: id, OwnerID: record.Owner}
	plan.apps[id] = AppRow{
		Label:         id,
		OwnerID:       record.Owner,
		Kind:          kind,
		Status:        record.Status,
		Ready:         record.Status == appStatusActive && record.Ready,
		Revision:      record.Revision,
		Generation:    max(record.Generation, 1),
		ExpiresAt:     record.ExpiresAt.UTC(),
		WorkspaceJSON: wsJSON,
	}
	return nil
}

func validateLegacyAppRecord(id string, record legacyEdgeRecord) error {
	if record.ID != "" && record.ID != id {
		return fmt.Errorf("storage: legacy app key %s mismatches record ID %s", id, record.ID)
	}
	if err := ValidateAppLabel(id); err != nil {
		return err
	}
	if err := ValidateCanonicalOwnerID(record.Owner); err != nil {
		return fmt.Errorf("storage: legacy app %s owner: %w", id, err)
	}
	return nil
}

func planCompletedLegacyApp(plan *legacyImportPlan, id string, record legacyEdgeRecord) error {
	if record.Status != appStatusExpired && record.Status != appStatusDeleted {
		return fmt.Errorf("storage: completed legacy app %s has status %q", id, record.Status)
	}
	plan.labels[id] = AppLabelRow{Label: id, OwnerID: record.Owner, FinalStatus: record.Status}
	return nil
}

func buildLegacyWorkspaceJSON(id string, record legacyEdgeRecord, origin legacyOriginState, opts LegacyAppImportOptions) (json.RawMessage, error) {
	local, hasLocal := origin.Apps[id]
	if record.Status == appStatusActive && opts.LocalOwner != "" && record.Owner != opts.LocalOwner && !hasLocal {
		return nil, fmt.Errorf("storage: active remote-origin app %s owned by %s must be drained before cutover", id, record.Owner)
	}
	if hasLocal && local.Record.Owner != "" && local.Record.Owner != record.Owner {
		return nil, fmt.Errorf("storage: legacy app %s owner mismatch between edge and origin", id)
	}
	ws := importedWorkspace{}
	if hasLocal {
		ws = importedWorkspace{
			MaxBytes:  local.MaxBytes,
			Root:      local.Root,
			Command:   local.Command,
			Port:      local.Port,
			Env:       local.Env,
			Phase:     local.Phase,
			Commit:    local.Commit,
			Candidate: local.Candidate,
		}
	}
	if failure, ok := origin.Failures[id]; ok && len(failure) > 0 {
		ws.Failure = failure
	}
	wsJSON, err := json.Marshal(ws)
	if err != nil {
		return nil, fmt.Errorf("storage: encode legacy workspace for %s: %w", id, err)
	}
	return wsJSON, nil
}

func planLegacyHostnames(plan *legacyImportPlan, legacyNames []legacyAppNameRow, opts LegacyAppImportOptions) error {
	liveByLabel := make(map[string]string)
	for _, row := range legacyNames {
		if err := ValidateStoredHostname(row.hostname); err != nil {
			return fmt.Errorf("storage: legacy hostname %q: %w", row.hostname, err)
		}
		if err := ValidateCanonicalOwnerID(row.ownerID); err != nil {
			return fmt.Errorf("storage: legacy hostname %q owner: %w", row.hostname, err)
		}
		label, _, _ := strings.Cut(row.hostname, ".")
		if err := attachLegacyHostname(plan, row, label, liveByLabel); err != nil {
			return err
		}
	}
	return addCurrentAliasesForActiveApps(plan, opts.Domains)
}

func attachLegacyHostname(plan *legacyImportPlan, row legacyAppNameRow, label string, liveByLabel map[string]string) error {
	if label == "apps" {
		plan.hostnames[row.hostname] = AppHostnameRow{Hostname: row.hostname, OwnerID: row.ownerID, Active: row.active}
		return nil
	}
	if row.active {
		if prior, exists := liveByLabel[label]; exists && prior != row.ownerID {
			return fmt.Errorf("storage: conflicting live hostname claim for label %s", label)
		}
		liveByLabel[label] = row.ownerID
	}
	labelRow, known := plan.labels[label]
	if known && labelRow.OwnerID == row.ownerID {
		app, unsettled := plan.apps[label]
		active := row.active && unsettled && app.Status == appStatusActive
		plan.hostnames[row.hostname] = AppHostnameRow{Hostname: row.hostname, OwnerID: row.ownerID, AppLabel: label, Active: active}
		return nil
	}
	if known && row.active {
		if app, unsettled := plan.apps[label]; unsettled && app.Status == appStatusActive {
			return fmt.Errorf("storage: live hostname %s owned by %s conflicts with app %s owned by %s", row.hostname, row.ownerID, label, labelRow.OwnerID)
		}
	}
	if !known {
		plan.labels[label] = AppLabelRow{Label: label}
	}
	plan.hostnames[row.hostname] = AppHostnameRow{Hostname: row.hostname, OwnerID: row.ownerID, Active: row.active}
	plan.summary.OrphanHostnames++
	return nil
}

func addCurrentAliasesForActiveApps(plan *legacyImportPlan, domains []string) error {
	for id, app := range plan.apps {
		if app.Status != appStatusActive {
			continue
		}
		for _, domain := range domains {
			host := id + "." + domain
			if err := ValidateStoredHostname(host); err != nil {
				return err
			}
			existing, exists := plan.hostnames[host]
			if !exists {
				plan.hostnames[host] = AppHostnameRow{Hostname: host, OwnerID: app.OwnerID, AppLabel: id, Active: true}
				continue
			}
			if existing.OwnerID != app.OwnerID || !existing.Active {
				return fmt.Errorf("storage: active alias %s conflicts with existing reservation", host)
			}
			existing.AppLabel = id
			plan.hostnames[host] = existing
		}
	}
	return nil
}

func planLegacyReceipts(plan *legacyImportPlan, edge legacyEdgeState) error {
	for ownerID, state := range edge.Owners {
		if err := ValidateCanonicalOwnerID(ownerID); err != nil {
			return fmt.Errorf("storage: legacy receipt owner %s: %w", ownerID, err)
		}
		resultJSON := state.Result
		if len(bytes.TrimSpace(resultJSON)) == 0 {
			resultJSON = json.RawMessage(`{}`)
		}
		plan.receipts[ownerID] = AppOwnerReceipt{
			OwnerID:    ownerID,
			Sequence:   state.Sequence,
			RequestID:  state.ID,
			BodyDigest: state.Digest,
			ResultJSON: resultJSON,
			ErrorText:  state.Error,
		}
	}
	return nil
}

func planLegacyUploads(plan *legacyImportPlan, origin legacyOriginState, opts LegacyAppImportOptions) error {
	if opts.LocalOwner == "" && (len(origin.Uploads) > 0 || len(origin.Receipts) > 0) {
		return errors.New("storage: local owner identity is required to import legacy uploads")
	}
	if err := planLegacyPendingUploads(plan, origin.Uploads, opts.LocalOwner); err != nil {
		return err
	}
	return planLegacyUploadReceipts(plan, origin.Receipts, opts.LocalOwner)
}

func planLegacyPendingUploads(plan *legacyImportPlan, uploads map[string]legacyOriginUpload, localOwner string) error {
	for id, u := range uploads {
		stateJSON, err := json.Marshal(importedUploadState{MaxBytes: u.MaxBytes, Size: u.Size})
		if err != nil {
			return fmt.Errorf("storage: encode legacy upload %s: %w", id, err)
		}
		plan.uploads[id] = AppUploadRow{
			UploadID:     id,
			OwnerID:      localOwner,
			ExpiresAt:    u.ExpiresAt.UTC(),
			RecipeDigest: u.Digest,
			StateJSON:    stateJSON,
		}
	}
	return nil
}

func planLegacyUploadReceipts(plan *legacyImportPlan, receipts map[string]legacyCreateReceipt, localOwner string) error {
	for id, r := range receipts {
		recordJSON, err := json.Marshal(r.Record)
		if err != nil {
			return fmt.Errorf("storage: encode legacy upload receipt %s: %w", id, err)
		}
		stateJSON, err := json.Marshal(importedUploadState{Completed: true, Record: recordJSON})
		if err != nil {
			return fmt.Errorf("storage: encode legacy receipt state %s: %w", id, err)
		}
		ownerID := r.Record.Owner
		if ownerID == "" {
			ownerID = localOwner
		}
		appLabel := ""
		if lbl, ok := plan.labels[r.Record.ID]; ok && lbl.OwnerID == ownerID {
			appLabel = r.Record.ID
		}
		plan.uploads[id] = AppUploadRow{
			UploadID:     id,
			OwnerID:      ownerID,
			ExpiresAt:    r.Record.ExpiresAt.UTC(),
			RecipeDigest: r.Digest,
			AppLabel:     appLabel,
			StateJSON:    stateJSON,
		}
	}
	return nil
}

func applyLegacyImportPlan(ctx context.Context, tx *sql.Tx, plan *legacyImportPlan) error {
	if err := importLabelsTx(ctx, tx, plan.labels); err != nil {
		return err
	}
	for _, app := range plan.apps {
		if err := insertAppRowTx(ctx, tx, app); err != nil {
			return err
		}
	}
	if err := importHostnamesTx(ctx, tx, plan.hostnames); err != nil {
		return err
	}
	for _, receipt := range plan.receipts {
		if err := UpsertOwnerReceiptTx(ctx, tx, receipt); err != nil {
			return err
		}
	}
	for _, upload := range plan.uploads {
		if err := UpsertAppUploadTx(ctx, tx, upload); err != nil {
			return err
		}
	}
	return nil
}

func importLabelsTx(ctx context.Context, tx *sql.Tx, labels map[string]AppLabelRow) error {
	for _, label := range labels {
		var owner, finalStatus any
		if label.OwnerID != "" {
			owner = label.OwnerID
		}
		if label.FinalStatus != "" {
			finalStatus = label.FinalStatus
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO app_registry_labels (label, owner_id, final_status) VALUES (?, ?, ?)", label.Label, owner, finalStatus); err != nil {
			return fmt.Errorf("storage: import label %s: %w", label.Label, err)
		}
	}
	return nil
}

func importHostnamesTx(ctx context.Context, tx *sql.Tx, hostnames map[string]AppHostnameRow) error {
	for _, host := range hostnames {
		var appLabel any
		if host.AppLabel != "" {
			appLabel = host.AppLabel
		}
		active := 0
		if host.Active {
			active = 1
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO app_registry_hostnames (hostname, owner_id, app_label, active) VALUES (?, ?, ?, ?)", host.Hostname, host.OwnerID, appLabel, active); err != nil {
			return fmt.Errorf("storage: import hostname %s: %w", host.Hostname, err)
		}
	}
	return nil
}

func verifyLegacyImportReadback(ctx context.Context, tx *sql.Tx, plan *legacyImportPlan) error {
	checks := []struct {
		table string
		want  int
	}{
		{"app_registry_labels", len(plan.labels)},
		{"app_registry_apps", len(plan.apps)},
		{"app_registry_hostnames", len(plan.hostnames)},
		{"app_registry_owner_receipts", len(plan.receipts)},
		{"app_registry_uploads", len(plan.uploads)},
	}
	for _, check := range checks {
		var got int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+check.table).Scan(&got); err != nil {
			return fmt.Errorf("storage: verify %s count: %w", check.table, err)
		}
		if got != check.want {
			return fmt.Errorf("storage: import readback %s count = %d, want %d", check.table, got, check.want)
		}
	}
	if err := verifyImportedHostnames(ctx, tx, plan.hostnames); err != nil {
		return err
	}
	return verifyImportedReceipts(ctx, tx, plan.receipts)
}

func verifyImportedHostnames(ctx context.Context, tx *sql.Tx, want map[string]AppHostnameRow) error {
	for hostname, expected := range want {
		var owner string
		var label sql.NullString
		var active int
		err := tx.QueryRowContext(ctx, "SELECT owner_id, app_label, active FROM app_registry_hostnames WHERE hostname = ?", hostname).Scan(&owner, &label, &active)
		if err != nil {
			return fmt.Errorf("storage: verify hostname %s: %w", hostname, err)
		}
		if owner != expected.OwnerID || label.String != expected.AppLabel || (active == 1) != expected.Active {
			return fmt.Errorf("storage: imported hostname %s readback mismatch", hostname)
		}
	}
	return nil
}

func verifyImportedReceipts(ctx context.Context, tx *sql.Tx, want map[string]AppOwnerReceipt) error {
	for ownerID, expected := range want {
		got, ok, err := GetOwnerReceiptTx(ctx, tx, ownerID)
		if err != nil {
			return fmt.Errorf("storage: verify receipt %s: %w", ownerID, err)
		}
		if !ok || got.Sequence != expected.Sequence || got.RequestID != expected.RequestID || got.BodyDigest != expected.BodyDigest || got.ErrorText != expected.ErrorText || !bytes.Equal(got.ResultJSON, expected.ResultJSON) {
			return fmt.Errorf("storage: imported receipt %s readback mismatch", ownerID)
		}
	}
	return nil
}

func finalizeLegacyImportTx(ctx context.Context, tx *sql.Tx, now time.Time, summary LegacyAppImportSummary) error {
	encoded, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("storage: encode import summary: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO app_registry_import (id, imported_at_ms, summary_json) VALUES (1, ?, ?)", now.UTC().UnixMilli(), string(encoded)); err != nil {
		return fmt.Errorf("storage: write import marker: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM private_app_state WHERE key IN ('apps.edge', 'apps.origin')"); err != nil {
		return fmt.Errorf("storage: delete consumed legacy app state: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS app_names"); err != nil {
		return fmt.Errorf("storage: drop legacy app_names: %w", err)
	}
	return nil
}
