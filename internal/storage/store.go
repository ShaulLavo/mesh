// Package storage owns the per-host SQLite metadata store.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/shaul/mesh/db/migrations"
	dbsqlc "github.com/shaul/mesh/internal/storage/sqlc"
)

const (
	sqliteDriver               = "sqlite"
	sqliteBusyTimeout          = "5000"
	sqliteCacheBusyTimeout     = 5 * time.Second
	sqliteCacheReadBusyTimeout = 150 * time.Millisecond
	sqliteMaxOpenConns         = 4
)

// ErrAdvisoryMigrationUnavailable marks a migration committed by another opener.
// Authoritative opens still return the original migration error.
var ErrAdvisoryMigrationUnavailable = errors.New("advisory cache migration unavailable")

// ErrAdvisoryWriteBusy identifies a cache transaction that could not acquire its
// writer lock. No transaction began, so callers may skip this observation.
var ErrAdvisoryWriteBusy = errors.New("advisory cache writer busy")

// Store owns one SQLite connection pool. Close it when the daemon stops.
type Store struct {
	db       *sql.DB
	queries  *dbsqlc.Queries
	path     string
	advisory bool

	appWriterMu   sync.Mutex
	appCommitHook func(context.Context, *sql.Tx) error

	closeOnce sync.Once
	closeErr  error
}

// Open opens databasePath, applies every pending migration, and returns a Store.
// The caller owns the parent state directory and supplies its path explicitly.
func Open(ctx context.Context, databasePath string) (*Store, error) {
	return open(ctx, databasePath, sqliteBusyTimeout, sqliteBusyTimeout, false)
}

// OpenAdvisory skips migration lock contention without delaying authoritative work.
// Pooled connections retain short reader waits; write admission owns its longer budget.
func OpenAdvisory(ctx context.Context, databasePath string) (*Store, error) {
	return open(ctx, databasePath, strconv.FormatInt(sqliteCacheReadBusyTimeout.Milliseconds(), 10), "0", true)
}

func open(ctx context.Context, databasePath, busyTimeout, migrationBusyTimeout string, advisory bool) (*Store, error) {
	dsn, err := sqliteDSN(databasePath, migrationBusyTimeout)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(sqliteDriver, dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: open %s: %w", databasePath, err)
	}
	db.SetMaxOpenConns(sqliteMaxOpenConns)
	db.SetMaxIdleConns(sqliteMaxOpenConns)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("storage: connect to %s: %w", databasePath, err)
	}
	if err := migrate(ctx, db, migrations.Files, advisory); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("storage: migrate %s: %w", databasePath, err)
	}
	if busyTimeout != migrationBusyTimeout {
		db, err = reopen(ctx, db, databasePath, busyTimeout)
		if err != nil {
			return nil, err
		}
	}
	return &Store{db: db, queries: dbsqlc.New(db), path: databasePath, advisory: advisory}, nil
}

func reopen(ctx context.Context, migrationDB *sql.DB, databasePath, busyTimeout string) (*sql.DB, error) {
	if err := migrationDB.Close(); err != nil {
		return nil, fmt.Errorf("storage: close migration connection %s: %w", databasePath, err)
	}
	dsn, err := sqliteDSN(databasePath, busyTimeout)
	if err != nil {
		return nil, err
	}
	// Isolation levels do not select SQLite's BEGIN mode in modernc.
	dsn += "&_txlock=immediate"
	db, err := sql.Open(sqliteDriver, dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: reopen %s: %w", databasePath, err)
	}
	db.SetMaxOpenConns(sqliteMaxOpenConns)
	db.SetMaxIdleConns(sqliteMaxOpenConns)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("storage: reconnect to %s: %w", databasePath, err)
	}
	return db, nil
}

// Close releases every database handle. It is safe to call more than once.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.db.Close()
	})
	return s.closeErr
}

// UpsertHost records the complete current observation of a host.
func (s *Store) UpsertHost(ctx context.Context, host Host) (Host, error) {
	params, err := hostParams(host)
	if err != nil {
		return Host{}, err
	}
	row, err := s.queries.UpsertHost(ctx, params)
	if err != nil {
		return Host{}, fmt.Errorf("storage: upsert host %s: %w", host.ID, err)
	}
	persisted, err := hostFromRow(row)
	if err != nil {
		return Host{}, fmt.Errorf("storage: read upserted host %s: %w", host.ID, err)
	}
	return persisted, nil
}

// GetHost returns one host by its stable ID.
func (s *Store) GetHost(ctx context.Context, id HostID) (Host, error) {
	if err := validateHostID(id); err != nil {
		return Host{}, err
	}
	row, err := s.queries.GetHost(ctx, string(id))
	if err != nil {
		return Host{}, fmt.Errorf("storage: get host %s: %w", id, err)
	}
	host, err := hostFromRow(row)
	if err != nil {
		return Host{}, fmt.Errorf("storage: get host %s: %w", id, err)
	}
	return host, nil
}

// ListHosts returns hosts in descending order of last observation.
func (s *Store) ListHosts(ctx context.Context) ([]Host, error) {
	rows, err := s.queries.ListHosts(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage: list hosts: %w", err)
	}
	hosts := make([]Host, 0, len(rows))
	for _, row := range rows {
		host, err := hostFromRow(row)
		if err != nil {
			return nil, fmt.Errorf("storage: list hosts: %w", err)
		}
		hosts = append(hosts, host)
	}
	return hosts, nil
}

// UpsertSession records the complete current observation of a session.
func (s *Store) UpsertSession(ctx context.Context, session Session) (Session, error) {
	params, err := sessionParams(session)
	if err != nil {
		return Session{}, err
	}
	row, err := s.queries.UpsertSession(ctx, params)
	if err != nil {
		return Session{}, fmt.Errorf("storage: upsert session %s/%s: %w", session.HostID, session.ID, err)
	}
	persisted, err := sessionFromRow(row)
	if err != nil {
		return Session{}, fmt.Errorf("storage: read upserted session %s/%s: %w", session.HostID, session.ID, err)
	}
	return persisted, nil
}

// GetSession returns one session by its host and session IDs.
func (s *Store) GetSession(ctx context.Context, hostID HostID, sessionID SessionID) (Session, error) {
	if err := validateHostID(hostID); err != nil {
		return Session{}, err
	}
	if err := validateSessionID(sessionID); err != nil {
		return Session{}, err
	}
	row, err := s.queries.GetSession(ctx, dbsqlc.GetSessionParams{
		HostID: string(hostID),
		ID:     string(sessionID),
	})
	if err != nil {
		return Session{}, fmt.Errorf("storage: get session %s/%s: %w", hostID, sessionID, err)
	}
	session, err := sessionFromRow(row)
	if err != nil {
		return Session{}, fmt.Errorf("storage: get session %s/%s: %w", hostID, sessionID, err)
	}
	return session, nil
}

// ListHostSessions returns every session for hostID, newest first.
func (s *Store) ListHostSessions(ctx context.Context, hostID HostID) ([]Session, error) {
	if err := validateHostID(hostID); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListHostSessions(ctx, string(hostID))
	if err != nil {
		return nil, fmt.Errorf("storage: list host %s sessions: %w", hostID, err)
	}
	return sessionsFromRows(rows, fmt.Sprintf("list host %s sessions", hostID))
}

// ListSessionsByState returns every session in state, newest first.
func (s *Store) ListSessionsByState(ctx context.Context, state SessionState) ([]Session, error) {
	if err := validateState(state); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListSessionsByState(ctx, string(state))
	if err != nil {
		return nil, fmt.Errorf("storage: list %s sessions: %w", state, err)
	}
	return sessionsFromRows(rows, fmt.Sprintf("list %s sessions", state))
}

// SetSessionState updates the observed state without changing session metadata.
func (s *Store) SetSessionState(ctx context.Context, hostID HostID, sessionID SessionID, state SessionState, exitCode *int) (Session, error) {
	if err := validateHostID(hostID); err != nil {
		return Session{}, err
	}
	if err := validateSessionID(sessionID); err != nil {
		return Session{}, err
	}
	if err := validateState(state); err != nil {
		return Session{}, err
	}
	if err := validateExit(state, exitCode); err != nil {
		return Session{}, fmt.Errorf("storage: session %s: %w", sessionID, err)
	}
	row, err := s.queries.SetSessionState(ctx, dbsqlc.SetSessionStateParams{
		State:    string(state),
		ExitCode: intToInt64(exitCode),
		HostID:   string(hostID),
		ID:       string(sessionID),
	})
	if err != nil {
		return Session{}, fmt.Errorf("storage: set session %s/%s state: %w", hostID, sessionID, err)
	}
	persisted, err := sessionFromRow(row)
	if err != nil {
		return Session{}, fmt.Errorf("storage: read session %s/%s state: %w", hostID, sessionID, err)
	}
	return persisted, nil
}

// ReconcileHost atomically records a host and replaces its active session
// observations. Existing running or detached rows missing from observed become
// interrupted. Exited and already interrupted history remains intact.
func (s *Store) ReconcileHost(ctx context.Context, host Host, observed []ObservedSession) error {
	hostValues, err := hostParams(host)
	if err != nil {
		return err
	}
	hostID := host.ID
	sessions := make([]Session, len(observed))
	for i, row := range observed {
		sessions[i] = row.Session
	}
	params, err := sessionChangeParams(hostID, sessions)
	if err != nil {
		return err
	}

	facts := make([]*dbsqlc.InsertSessionFactsParams, len(observed))
	for i, row := range observed {
		facts[i], err = sessionFactsParams(row)
		if err != nil {
			return err
		}
	}

	tx, release, err := s.beginCatalogWrite(ctx)
	if err != nil {
		return fmt.Errorf("storage: reconcile host %s: begin transaction: %w", hostID, err)
	}
	defer release()
	defer tx.Rollback() //nolint:errcheck // commit decides the transaction outcome
	queries := s.queries.WithTx(tx)
	if _, err := queries.UpsertHost(ctx, hostValues); err != nil {
		return fmt.Errorf("storage: reconcile host %s: upsert host: %w", hostID, err)
	}
	if err := queries.DeleteHostSessionFacts(ctx, string(hostID)); err != nil {
		return fmt.Errorf("storage: reconcile host %s: clear facts: %w", hostID, err)
	}

	if err := queries.InterruptActiveSessionsForHost(ctx, string(hostID)); err != nil {
		return fmt.Errorf("storage: reconcile host %s: interrupt missing sessions: %w", hostID, err)
	}
	if err := reconcileObservedSessions(ctx, queries, params, facts); err != nil {
		return err
	}

	if err := commitTx(ctx, tx); err != nil {
		return fmt.Errorf("storage: reconcile host %s: commit: %w", hostID, err)
	}
	return nil
}

// No shared-row update may follow facts insertion. Upsert can retain a newer
// attachment, in which case the incoming facts do not describe the stored row.
func reconcileObservedSessions(ctx context.Context, queries *dbsqlc.Queries, params []dbsqlc.UpsertSessionParams, facts []*dbsqlc.InsertSessionFactsParams) error {
	for i, p := range params {
		row, err := queries.UpsertSession(ctx, p)
		if err != nil {
			return fmt.Errorf("storage: reconcile host %s: upsert session %s: %w", p.HostID, p.ID, err)
		}
		if !equalOptionalMillis(row.LastAttachedAt, p.LastAttachedAt) {
			facts[i] = nil
		}
	}
	for _, fact := range facts {
		if fact == nil {
			continue
		}
		if err := queries.InsertSessionFacts(ctx, *fact); err != nil {
			return fmt.Errorf("storage: reconcile host %s: insert facts for %s: %w", fact.HostID, fact.SessionID, err)
		}
	}
	return nil
}

func equalOptionalMillis(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ListObservedHostSessions joins base rows and facts in one SQLite snapshot.
func (s *Store) ListObservedHostSessions(ctx context.Context, hostID HostID) ([]ObservedSession, error) {
	if err := validateHostID(hostID); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListObservedHostSessions(ctx, string(hostID))
	if err != nil {
		return nil, fmt.Errorf("storage: list host %s observed sessions: %w", hostID, err)
	}
	result := make([]ObservedSession, len(rows))
	for i, row := range rows {
		result[i], err = observedSessionFromRow(row)
		if err != nil {
			return nil, fmt.Errorf("storage: decode host %s observed session %s: %w", hostID, row.ID, err)
		}
	}
	return result, nil
}

func validFactBoolean(value *int64) bool {
	return value != nil && (*value == 0 || *value == 1)
}

func observedSessionFromRow(row dbsqlc.ListObservedHostSessionsRow) (ObservedSession, error) {
	base, err := sessionFromRow(dbsqlc.Session{
		ID: row.ID, HostID: row.HostID, Command: row.Command, Cwd: row.Cwd,
		State: row.State, CreatedAt: row.CreatedAt, LastAttachedAt: row.LastAttachedAt,
		ExitCode: row.ExitCode, LastOutputSequence: row.LastOutputSequence,
	})
	if err != nil {
		return ObservedSession{}, err
	}
	observed := ObservedSession{Session: base}
	if row.SessionID == nil {
		return observed, nil
	}
	if row.Label == nil || !validFactBoolean(row.Hibernated) || !validFactBoolean(row.RecoveryPending) {
		return ObservedSession{}, errors.New("invalid cached session facts")
	}
	observed.Facts = &SessionFacts{Hibernated: *row.Hibernated == 1, RecoveryPending: *row.RecoveryPending == 1, Label: *row.Label, DetachedAt: timeFromMillis(row.DetachedAt)}
	if _, err := sessionFactsParams(observed); err != nil {
		return ObservedSession{}, err
	}
	return observed, nil
}

func sessionsFromRows(rows []dbsqlc.Session, operation string) ([]Session, error) {
	sessions := make([]Session, 0, len(rows))
	for _, row := range rows {
		session, err := sessionFromRow(row)
		if err != nil {
			return nil, fmt.Errorf("storage: %s: %w", operation, err)
		}
		sessions = append(sessions, session)
	}
	return sessions, nil
}

func migrate(ctx context.Context, db *sql.DB, sources fs.FS, advisory bool) error {
	if advisory {
		// Goose retries missing version-table creation even with SQLite's writer wait disabled.
		if err := ensureAdvisoryVersionTable(ctx, db); err != nil {
			return fmt.Errorf("initialize advisory migration history: %w", err)
		}
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, sources, goose.WithTableName(goose.DefaultTablename))
	if err != nil {
		return fmt.Errorf("create Goose provider: %w", err)
	}
	if err := rejectNewerSchema(ctx, provider); err != nil {
		return err
	}
	if advisory {
		if err := probeAdvisoryMigrationWriter(ctx, db, provider); err != nil {
			return err
		}
	}
	if _, err := provider.Up(ctx); err != nil {
		if advisory && isAdvisoryMigrationRace(ctx, provider, err) {
			return fmt.Errorf("%w: %w", ErrAdvisoryMigrationUnavailable, err)
		}
		return fmt.Errorf("apply Goose migrations: %w", err)
	}
	return nil
}

func rejectNewerSchema(ctx context.Context, provider *goose.Provider) error {
	var supported int64
	for _, source := range provider.ListSources() {
		supported = max(supported, source.Version)
	}
	current, err := provider.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("read database migration version: %w", err)
	}
	if current > supported {
		return fmt.Errorf("storage: database schema %d is newer than this Mesh build supports (%d)", current, supported)
	}
	return nil
}

func isAdvisoryMigrationRace(ctx context.Context, provider *goose.Provider, err error) bool {
	var partial *goose.PartialError
	if !errors.As(err, &partial) {
		return false
	}
	// Goose commits the version and schema together. A recorded version proves
	// another opener won; missing history keeps permanent schema failures fatal.
	version, readErr := provider.GetDBVersion(ctx)
	return readErr == nil && version >= partial.Failed.Source.Version
}

// probeAdvisoryMigrationWriter fails fast when pending migrations cannot be written.
// Goose parses every pending source in both directions before its first write,
// and its parser draws a 4 MiB scan buffer per line, so behind a held writer
// that work only delays SQLITE_BUSY past the caller's budget.
func probeAdvisoryMigrationWriter(ctx context.Context, db *sql.DB, provider *goose.Provider) error {
	pending, err := provider.HasPending(ctx)
	if err != nil {
		return fmt.Errorf("check pending migrations: %w", err)
	}
	if !pending {
		return nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("reserve migration writer probe: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		var sqliteErr *sqlite.Error
		if errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY {
			return fmt.Errorf("claim migration writer: %w", err)
		}
		// Other failures, such as a read-only database, keep Goose's own error.
		return nil
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		return fmt.Errorf("release migration writer probe: %w", err)
	}
	return nil
}

func ensureAdvisoryVersionTable(ctx context.Context, db *sql.DB) error {
	store, err := database.NewStore(database.DialectSQLite3, goose.DefaultTablename)
	if err != nil {
		return fmt.Errorf("create migration history store: %w", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration history setup: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)", goose.DefaultTablename).Scan(&exists); err != nil {
		return fmt.Errorf("check migration history table: %w", err)
	}
	if exists {
		return nil
	}
	if err := store.CreateVersionTable(ctx, tx); err != nil {
		return fmt.Errorf("create migration history table: %w", err)
	}
	if err := store.Insert(ctx, tx, database.InsertRequest{Version: 0}); err != nil {
		return fmt.Errorf("record initial migration version: %w", err)
	}
	if err := commitTx(ctx, tx); err != nil {
		return fmt.Errorf("commit migration history setup: %w", err)
	}
	return nil
}

func sqliteDSN(databasePath, busyTimeout string) (string, error) {
	if databasePath == "" {
		return "", fmt.Errorf("storage: empty database path")
	}
	abs, err := filepath.Abs(databasePath)
	if err != nil {
		return "", fmt.Errorf("storage: resolve database path %s: %w", databasePath, err)
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	query := u.Query()
	query.Set("_busy_timeout", busyTimeout)
	query.Set("_foreign_keys", "on")
	query.Set("_journal_mode", "WAL")
	query.Set("_synchronous", "NORMAL")
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// RetireSessions deletes the given finished sessions for one host. The caller
// decides what to retire; this refuses to touch a running session, so a
// mistaken ID cannot remove a live record.
//
// Nothing deleted a session row before, so the reconciler re-read and
// re-upserted the whole history every tick and session.listed eventually
// outgrew the 4 MiB frame cap, at which point mesh ls failed permanently.
func (s *Store) RetireSessions(ctx context.Context, hostID HostID, retired []SessionID) (int64, error) {
	if len(retired) == 0 {
		return 0, nil
	}
	ids := make([]string, 0, len(retired))
	for _, id := range retired {
		ids = append(ids, string(id))
	}
	deleted, err := s.queries.DeleteRetiredHostSessions(ctx, dbsqlc.DeleteRetiredHostSessionsParams{
		HostID:  string(hostID),
		Retired: ids,
	})
	if err != nil {
		return 0, fmt.Errorf("storage: retire sessions for host %s: %w", hostID, err)
	}
	return deleted, nil
}
