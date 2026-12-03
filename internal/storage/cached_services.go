package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/privatetls"
	meshserve "github.com/shaul/mesh/internal/serve"
	dbsqlc "github.com/shaul/mesh/internal/storage/sqlc"
)

const MaximumCachedServices = 8192

// ReplaceCachedServices atomically records host and replaces its complete
// cached service list after one successful live query. If prepareCommit is
// supplied, it must succeed after the replacement is staged and before commit.
func (s *Store) ReplaceCachedServices(ctx context.Context, host Host, services []CachedService, prepareCommit func() error) error {
	if ctx == nil {
		return errors.New("storage: nil cached-service context")
	}
	if len(services) > meshserve.MaximumServices {
		return fmt.Errorf("storage: cached service count %d exceeds %d", len(services), meshserve.MaximumServices)
	}
	hostValues, err := hostParams(host)
	if err != nil {
		return err
	}
	rows, err := cachedServiceReplacementRows(host.ID, services)
	if err != nil {
		return err
	}

	tx, release, err := s.beginCatalogWrite(ctx)
	if err != nil {
		return fmt.Errorf("storage: begin cached-service replacement: %w", err)
	}
	defer release()
	defer tx.Rollback() //nolint:errcheck // commit is authoritative
	if err := stageCachedServiceReplacement(ctx, s.queries.WithTx(tx), hostValues, rows); err != nil {
		return err
	}
	if err := commitCachedServiceReplacement(ctx, tx, prepareCommit); err != nil {
		return fmt.Errorf("storage: commit cached services for host %s: %w", host.ID, err)
	}
	return nil
}

func commitCachedServiceReplacement(ctx context.Context, tx *sql.Tx, prepareCommit func() error) error {
	// database/sql can roll back the staged replacement as soon as the caller cancels.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cached-service transaction context ended: %w", err)
	}
	if prepareCommit != nil {
		if err := prepareCommit(); err != nil {
			return fmt.Errorf("storage: prepare cached-service commit: %w", err)
		}
	}
	return commitTx(ctx, tx)
}

func stageCachedServiceReplacement(ctx context.Context, queries *dbsqlc.Queries, host dbsqlc.UpsertHostParams, rows []dbsqlc.UpsertCachedServiceParams) error {
	if _, err := queries.UpsertHost(ctx, host); err != nil {
		return fmt.Errorf("storage: cache service host %s: %w", host.ID, err)
	}
	if err := queries.DeleteCachedServicesForHost(ctx, host.ID); err != nil {
		return fmt.Errorf("storage: clear cached services for host %s: %w", host.ID, err)
	}
	for _, row := range rows {
		if err := queries.UpsertCachedService(ctx, row); err != nil {
			return fmt.Errorf("storage: cache service %s/%s: %w", row.HostID, row.Name, err)
		}
	}
	total, err := queries.CountCachedServices(ctx)
	if err != nil {
		return fmt.Errorf("storage: count cached services: %w", err)
	}
	if total > MaximumCachedServices {
		return fmt.Errorf("storage: cached service count %d exceeds %d", total, MaximumCachedServices)
	}
	return nil
}

func cachedServiceReplacementRows(hostID HostID, services []CachedService) ([]dbsqlc.UpsertCachedServiceParams, error) {
	rows := make([]dbsqlc.UpsertCachedServiceParams, len(services))
	seen := make(map[string]struct{}, len(services))
	for index, service := range services {
		row, err := cachedServiceParams(service)
		if err != nil {
			return nil, err
		}
		if service.HostID != hostID {
			return nil, fmt.Errorf("storage: cached service %s belongs to host %s, want %s", service.Service.Name, service.HostID, hostID)
		}
		if _, exists := seen[service.Service.Name]; exists {
			return nil, fmt.Errorf("storage: duplicate cached service %s", service.Service.Name)
		}
		seen[service.Service.Name] = struct{}{}
		rows[index] = row
	}
	return rows, nil
}

// ListCachedServices returns the last complete service list observed for host.
func (s *Store) ListCachedServices(ctx context.Context, hostID HostID) ([]CachedService, error) {
	if ctx == nil {
		return nil, errors.New("storage: nil cached-service context")
	}
	if err := validateHostID(hostID); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListCachedServicesForHost(ctx, string(hostID))
	if err != nil {
		return nil, fmt.Errorf("storage: list cached services for host %s: %w", hostID, err)
	}
	if len(rows) > meshserve.MaximumServices {
		return nil, fmt.Errorf("storage: cached service count %d exceeds %d", len(rows), meshserve.MaximumServices)
	}
	result := make([]CachedService, len(rows))
	for index, row := range rows {
		cached, err := cachedServiceFromRow(row)
		if err != nil {
			return nil, fmt.Errorf("storage: decode cached service %s/%s: %w", row.HostID, row.Name, err)
		}
		result[index] = cached
	}
	return result, nil
}

// ListAllCachedServices returns a bounded snapshot for concurrent CLI fallback.
func (s *Store) ListAllCachedServices(ctx context.Context) ([]CachedService, error) {
	if ctx == nil {
		return nil, errors.New("storage: nil cached-service context")
	}
	rows, err := s.queries.ListCachedServices(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage: list cached services: %w", err)
	}
	if len(rows) > MaximumCachedServices {
		return nil, fmt.Errorf("storage: cached service count exceeds %d", MaximumCachedServices)
	}
	result := make([]CachedService, len(rows))
	for index, row := range rows {
		cached, err := cachedServiceFromRow(row)
		if err != nil {
			return nil, fmt.Errorf("storage: decode cached service %s/%s: %w", row.HostID, row.Name, err)
		}
		result[index] = cached
	}
	return result, nil
}

func cachedServiceParams(cached CachedService) (dbsqlc.UpsertCachedServiceParams, error) {
	if err := validateHostID(cached.HostID); err != nil {
		return dbsqlc.UpsertCachedServiceParams{}, err
	}
	if cached.PrivateName != "" {
		if err := privatetls.ValidatePrivateName(cached.PrivateName); err != nil {
			return dbsqlc.UpsertCachedServiceParams{}, fmt.Errorf("storage: cached private name: %w", err)
		}
	}
	service, err := meshserve.Normalize(cached.Service)
	if err != nil {
		return dbsqlc.UpsertCachedServiceParams{}, fmt.Errorf("storage: cached service on host %s: %w", cached.HostID, err)
	}
	if len(cached.Problem) > meshserve.MaximumServiceProblemBytes {
		return dbsqlc.UpsertCachedServiceParams{}, fmt.Errorf("storage: cached service %s problem exceeds %d bytes", service.Name, meshserve.MaximumServiceProblemBytes)
	}
	if cached.Healthy && cached.Problem != "" {
		return dbsqlc.UpsertCachedServiceParams{}, fmt.Errorf("storage: healthy cached service %s has a problem", service.Name)
	}
	observedAt, err := timeMillis("cached service observation", cached.ObservedAt)
	if err != nil {
		return dbsqlc.UpsertCachedServiceParams{}, err
	}
	listens, err := encodeListens(service.Listens)
	if err != nil {
		return dbsqlc.UpsertCachedServiceParams{}, err
	}
	return dbsqlc.UpsertCachedServiceParams{
		DisplayName: service.DisplayName,
		HostID:      string(cached.HostID), PrivateName: cached.PrivateName, Name: service.Name, Kind: string(service.Kind), Target: service.Target,
		PrivateHost: service.PrivateHost, Healthy: boolInt64(cached.Healthy),
		Problem: cached.Problem, ObservedAt: observedAt, Isolate: boolInt64(service.Isolate), LocalOnly: boolInt64(service.LocalOnly), Listens: listens,
	}, nil
}

func cachedServiceFromRow(row dbsqlc.CachedService) (CachedService, error) {
	isolate, err := sqliteBool("isolate", row.Isolate)
	if err != nil {
		return CachedService{}, err
	}

	healthy, err := sqliteBool("healthy", row.Healthy)
	if err != nil {
		return CachedService{}, err
	}
	localOnly, err := sqliteBool("local_only", row.LocalOnly)
	if err != nil {
		return CachedService{}, err
	}
	cached := CachedService{
		HostID: HostID(row.HostID), PrivateName: row.PrivateName,
		Service: meshserve.Service{
			DisplayName: row.DisplayName, Name: row.Name, Kind: meshserve.Kind(row.Kind), Target: row.Target,
			PrivateHost: row.PrivateHost, Isolate: isolate, LocalOnly: localOnly,
		},
		Healthy: healthy, Problem: row.Problem, ObservedAt: time.UnixMilli(row.ObservedAt).UTC(),
	}
	if err := decodeDemand(row.Listens, "", &cached.Service); err != nil {
		return CachedService{}, fmt.Errorf("decode cached listeners: %w", err)
	}
	if _, err := cachedServiceParams(cached); err != nil {
		return CachedService{}, err
	}
	return cached, nil
}

// CatalogDirectory locates the policy gate beside this advisory database.
func (s *Store) CatalogDirectory() string { return filepath.Dir(s.path) }

// InvalidateCachedServices removes only the named remote snapshots.
func (s *Store) InvalidateCachedServices(ctx context.Context, hosts []string) error {
	tx, release, err := s.beginCatalogWrite(ctx)
	if err != nil {
		return fmt.Errorf("begin cached-service invalidation: %w", err)
	}
	defer release()
	defer func() { _ = tx.Rollback() }()
	queries := s.queries.WithTx(tx)
	for _, id := range hosts {
		if err := queries.DeleteCachedServicesForHost(ctx, id); err != nil {
			return fmt.Errorf("invalidate cached services: %w", err)
		}
	}
	if err := commitTx(ctx, tx); err != nil {
		return fmt.Errorf("commit cached-service invalidation: %w", err)
	}
	return nil
}
