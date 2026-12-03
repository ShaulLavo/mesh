package cli

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/storage"
)

const catalogDatabaseName = "mesh.db"

// SQLiteCatalogCache keeps the last catalog observed from each adopted host.
type SQLiteCatalogCache struct {
	policyMu    sync.Mutex
	policyToken domainpolicy.CatalogToken
	store       *storage.Store
	now         func() time.Time
	stateDir    string

	openErr     error
	openErrOnce sync.Once
}

// OpenCatalogCache opens the metadata database shared with the local daemon.
func OpenCatalogCache(ctx context.Context) (*SQLiteCatalogCache, error) {
	stateDir, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	store, err := storage.OpenAdvisory(ctx, filepath.Join(stateDir, catalogDatabaseName))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("open catalog cache: %w", ctx.Err())
		}
		var sqliteErr *sqlite.Error
		busy := errors.As(err, &sqliteErr) && (sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY || sqliteErr.Code()&0xff == sqlite3.SQLITE_LOCKED)
		if !busy && !errors.Is(err, storage.ErrAdvisoryMigrationUnavailable) {
			return nil, fmt.Errorf("open catalog cache: %w", err)
		}
		// Another command can own schema setup. Live queries must still run;
		// defer one diagnostic to the existing cache warning path.
		return &SQLiteCatalogCache{now: time.Now, openErr: err}, nil
	}
	cache := &SQLiteCatalogCache{store: store, now: time.Now, stateDir: stateDir}
	if err := cache.bindServicePolicy(ctx); err != nil {
		log.Printf("catalog policy: %v", err)
	}
	return cache, nil
}

// Close closes the cache database.
func (c *SQLiteCatalogCache) Close() error {
	if c.store == nil {
		return nil
	}
	return c.store.Close()
}

func (c *SQLiteCatalogCache) unavailable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("catalog cache: %w", err)
	}
	var err error
	c.openErrOnce.Do(func() { err = c.openErr })
	return err
}

// Load returns the last catalog observed for host.
func (c *SQLiteCatalogCache) Load(ctx context.Context, host HostRecord) ([]protocol.SessionInfo, error) {
	if c.store == nil {
		return nil, c.unavailable(ctx)
	}
	rows, err := c.store.ListHostSessions(ctx, storage.HostID(host.ID))
	if err != nil {
		return nil, err
	}
	result := make([]protocol.SessionInfo, len(rows))
	for i, row := range rows {
		result[i] = cachedSessionInfo(row)
	}
	return result, nil
}

// CachedSession preserves whether the scalar facts were actually observed.
type CachedSession struct {
	Info  protocol.SessionInfo
	Facts *storage.SessionFacts
}

func cachedSessionInfo(row storage.Session) protocol.SessionInfo {
	return protocol.SessionInfo{
		ID:                 string(row.ID),
		HostID:             string(row.HostID),
		Command:            append([]string(nil), row.Command...),
		Cwd:                row.Cwd,
		State:              string(row.State),
		CreatedAt:          row.CreatedAt,
		LastAttachedAt:     cloneTime(row.LastAttachedAt),
		ExitCode:           cloneInt(row.ExitCode),
		LastOutputSequence: row.LastOutputSequence,
	}
}

// LoadObserved is the agent's joined read. Human Load never decodes facts.
func (c *SQLiteCatalogCache) LoadObserved(ctx context.Context, host HostRecord) ([]CachedSession, error) {
	if c.store == nil {
		return nil, c.unavailable(ctx)
	}
	rows, err := c.store.ListObservedHostSessions(ctx, storage.HostID(host.ID))
	if err != nil {
		return nil, fmt.Errorf("load observed catalog: %w", err)
	}
	result := make([]CachedSession, len(rows))
	for i, row := range rows {
		result[i] = CachedSession{Info: cachedSessionInfo(row.Session), Facts: row.Facts}
	}
	return result, nil
}

func observedSessionFacts(row protocol.SessionInfo) storage.SessionFacts {
	return storage.SessionFacts{Hibernated: Hibernation(row) != nil, RecoveryPending: row.RecoveryPending, Label: row.Label, DetachedAt: cloneTime(row.DetachedAt)}
}

// Save reports whether shared rows committed, without certifying picker facts.
// A skipped advisory write returns false without a caller-visible error.
func (c *SQLiteCatalogCache) Save(ctx context.Context, host HostRecord, rows []protocol.SessionInfo) (bool, error) {
	return c.saveSessions(ctx, host, rows, false)
}

// SaveObserved records a complete successful agent session.list observation.
func (c *SQLiteCatalogCache) SaveObserved(ctx context.Context, host HostRecord, rows []protocol.SessionInfo) (bool, error) {
	return c.saveSessions(ctx, host, rows, true)
}

func (c *SQLiteCatalogCache) saveSessions(ctx context.Context, host HostRecord, rows []protocol.SessionInfo, complete bool) (bool, error) {
	if c.store == nil {
		return false, c.unavailable(ctx)
	}
	observed := make([]storage.ObservedSession, len(rows))
	for i, row := range rows {
		if row.HostID != host.ID {
			return false, fmt.Errorf("host %s listed a session for a different host", HostLabel(host))
		}
		observed[i].Session = storage.Session{
			ID:                 storage.SessionID(row.ID),
			HostID:             storage.HostID(row.HostID),
			Command:            append([]string(nil), row.Command...),
			Cwd:                row.Cwd,
			State:              storage.SessionState(row.State),
			CreatedAt:          row.CreatedAt,
			LastAttachedAt:     cloneTime(row.LastAttachedAt),
			ExitCode:           cloneInt(row.ExitCode),
			LastOutputSequence: row.LastOutputSequence,
		}
		if complete {
			facts := observedSessionFacts(row)
			observed[i].Facts = &facts
		}
	}
	at := c.now().UTC().Truncate(time.Millisecond)
	saved, err := catalogWriteOutcome(ctx, host, "sessions", c.store.ReconcileHost(ctx, cachedHost(host, at), observed))
	if saved {
		c.recordReply(host, at)
	}
	return saved, err
}

// LoadAllServices returns the bounded cached service snapshot keyed by host ID.
func (c *SQLiteCatalogCache) LoadAllServices(ctx context.Context, hosts []HostRecord) (map[string][]storage.CachedService, error) {
	if c.store == nil {
		// A snapshot failure aborts service discovery before live fan-out.
		// Leave the warning for a subsequent live result's cache save.
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("load service cache: %w", err)
		}
		return nil, nil
	}
	rows, err := c.readServiceSnapshots(ctx, hosts)
	if advisoryServicePolicyError(ctx, err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result := make(map[string][]storage.CachedService)
	for _, row := range rows {
		key := string(row.HostID)
		result[key] = append(result[key], row)
	}
	return result, nil
}

// LoadServices returns only the selected host's cached service snapshot. The
// picker uses this path on its hot refresh loop instead of scanning all hosts.
func (c *SQLiteCatalogCache) LoadServices(ctx context.Context, host HostRecord) ([]storage.CachedService, error) {
	if c.store == nil {
		return nil, c.unavailable(ctx)
	}
	var rows []storage.CachedService
	err := c.withServicePolicy(ctx, func(gate *domainpolicy.CatalogGate) error {
		snapshot := gate.Policy.Snapshots[host.ID]
		if !snapshot.Complete || snapshot.Identity != host.MeshIdentity {
			return nil
		}
		var err error
		rows, err = c.store.ListCachedServices(ctx, storage.HostID(host.ID))
		if err != nil {
			return fmt.Errorf("read validated service snapshot: %w", err)
		}
		for index := range rows {
			rows[index].Policy = gate.Policy.CatalogToken
		}
		return nil
	})
	if advisoryServicePolicyError(ctx, err) {
		return nil, nil
	}
	return rows, err
}

// SaveServices atomically replaces the cached list after a live service.list.
func (c *SQLiteCatalogCache) SaveServices(ctx context.Context, host HostRecord, privateName string, rows []protocol.ServiceInfo) (bool, error) {
	if c.store == nil {
		return false, c.unavailable(ctx)
	}
	now := c.now().UTC()
	services := make([]storage.CachedService, len(rows))
	for index, row := range rows {
		validated, err := validateRemoteService(row)
		if err != nil {
			return false, fmt.Errorf("cache host %s service: %w", HostLabel(host), err)
		}
		definition := protocol.ServiceFromInfo(validated)
		definition.Demand = nil
		services[index] = storage.CachedService{
			HostID: storage.HostID(host.ID), PrivateName: privateName,
			Service: definition,
			Healthy: validated.Healthy, Problem: validated.Problem, ObservedAt: now,
		}
	}
	err := c.withServicePolicy(ctx, func(gate *domainpolicy.CatalogGate) error {
		return c.replaceServiceSnapshot(ctx, gate, cachedHost(host, now), services)
	})
	saved, err := catalogWriteOutcome(ctx, host, "services", err)
	if saved {
		c.recordReply(host, now)
	}
	return saved, err
}

func (c *SQLiteCatalogCache) replaceServiceSnapshot(ctx context.Context, gate *domainpolicy.CatalogGate, host storage.Host, services []storage.CachedService) error {
	key := string(host.ID)
	previous, existed := gate.Policy.Snapshots[key]
	complete := domainpolicy.CatalogSnapshot{Identity: host.MeshIdentity, Complete: true}
	if len(gate.Policy.Snapshots) >= maximumConfiguredHosts && !existed {
		return errors.New("catalog policy: snapshot limit reached")
	}
	markStarted := false
	markIncomplete := func() error {
		markStarted = true
		gate.Policy.Snapshots[key] = domainpolicy.CatalogSnapshot{Identity: host.MeshIdentity}
		if err := gate.Save(); err != nil {
			return fmt.Errorf("mark service snapshot incomplete: %w", err)
		}
		return nil
	}
	var prepareCommit func() error
	// A complete marker for this identity covers either atomic SQLite snapshot.
	if previous != complete {
		prepareCommit = markIncomplete
	}
	if err := c.store.ReplaceCachedServices(ctx, host, services, prepareCommit); err != nil {
		// A rejected snapshot stays fenced even when the failure came before
		// commit preparation. A skipped advisory write preserves the last one.
		if !markStarted && ctx.Err() == nil && !errors.Is(err, storage.ErrAdvisoryWriteBusy) {
			err = errors.Join(err, markIncomplete())
		}
		return fmt.Errorf("replace service snapshot: %w", err)
	}
	if prepareCommit == nil {
		return nil
	}
	gate.Policy.Snapshots[key] = complete
	if err := gate.Save(); err != nil {
		return fmt.Errorf("complete service snapshot: %w", err)
	}
	return nil
}

func cachedHost(host HostRecord, observedAt time.Time) storage.Host {
	var tailscaleName *string
	if host.TailscaleName != "" {
		name := host.TailscaleName
		tailscaleName = &name
	}
	return storage.Host{
		ID: storage.HostID(host.ID), MeshIdentity: host.MeshIdentity,
		TailscaleName: tailscaleName, LastSeenAt: observedAt,
	}
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneInt(value *int) *int {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func catalogWriteOutcome(ctx context.Context, host HostRecord, operation string, err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, fmt.Errorf("save catalog %s: %w", operation, ctx.Err())
	}
	if errors.Is(err, storage.ErrAdvisoryWriteBusy) || errors.Is(err, errCatalogPolicyChanged) || errors.Is(err, domainpolicy.ErrPolicyLockBusy) || errors.Is(err, domainpolicy.ErrPublicationPending) {
		log.Printf("catalog cache: skipped busy %s write for host %q: %v", operation, host.ID, err)
		return false, nil
	}
	return false, fmt.Errorf("save catalog %s: %w", operation, err)
}

func (c *SQLiteCatalogCache) readServiceSnapshots(ctx context.Context, hosts []HostRecord) ([]storage.CachedService, error) {
	var rows []storage.CachedService
	err := c.withServicePolicy(ctx, func(gate *domainpolicy.CatalogGate) error {
		all, err := c.store.ListAllCachedServices(ctx)
		if err != nil {
			return fmt.Errorf("read service snapshots: %w", err)
		}
		rows = validatedServiceSnapshots(all, hosts, gate.Policy)
		return nil
	})
	return rows, err
}

func validatedServiceSnapshots(all []storage.CachedService, hosts []HostRecord, policy domainpolicy.CatalogPolicy) []storage.CachedService {
	pins := make(map[string]string, len(hosts))
	for _, host := range hosts {
		pins[host.ID] = host.MeshIdentity
	}
	var rows []storage.CachedService
	for _, row := range all {
		snapshot := policy.Snapshots[string(row.HostID)]
		if !snapshot.Complete || snapshot.Identity != pins[string(row.HostID)] {
			continue
		}
		row.Policy = policy.CatalogToken
		rows = append(rows, row)
	}
	return rows
}
