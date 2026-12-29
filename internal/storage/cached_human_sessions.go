package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	dbsqlc "github.com/shaul/mesh/internal/storage/sqlc"
)

// SaveHumanSessions replaces only the filtered snapshot. Omitted sessions
// may still be running, and a later full list cannot identify their purpose.
func (s *Store) SaveHumanSessions(ctx context.Context, host Host, rows []ObservedSession) error {
	values, err := hostParams(host)
	if err != nil {
		return err
	}
	if err := validateHumanSnapshot(host.ID, rows); err != nil {
		return err
	}
	if rows == nil {
		rows = []ObservedSession{}
	}
	snapshot, err := json.Marshal(rows)
	if err != nil {
		return fmt.Errorf("storage: encode human sessions for host %s: %w", host.ID, err)
	}

	tx, release, err := s.beginCatalogWrite(ctx)
	if err != nil {
		return fmt.Errorf("storage: begin human session snapshot: %w", err)
	}
	defer release()
	defer func() { _ = tx.Rollback() }()
	queries := s.queries.WithTx(tx)
	if _, err := queries.UpsertHost(ctx, values); err != nil {
		return fmt.Errorf("storage: cache human session host %s: %w", host.ID, err)
	}
	if err := queries.SaveHumanSessions(ctx, dbsqlc.SaveHumanSessionsParams{HostID: string(host.ID), Snapshot: string(snapshot)}); err != nil {
		return fmt.Errorf("storage: cache human sessions for host %s: %w", host.ID, err)
	}
	return commitTx(ctx, tx)
}

func (s *Store) LoadHumanSessions(ctx context.Context, hostID HostID) ([]ObservedSession, error) {
	if err := validateHostID(hostID); err != nil {
		return nil, err
	}
	snapshot, err := s.queries.LoadHumanSessions(ctx, string(hostID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: load human sessions for host %s: %w", hostID, err)
	}
	var rows []ObservedSession
	if err := json.Unmarshal([]byte(snapshot), &rows); err != nil {
		return nil, fmt.Errorf("storage: decode human sessions for host %s: %w", hostID, err)
	}
	if err := validateHumanSnapshot(hostID, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func validateHumanSnapshot(hostID HostID, rows []ObservedSession) error {
	seen := make(map[SessionID]bool, len(rows))
	for _, row := range rows {
		if row.HostID != hostID || seen[row.ID] || row.Facts == nil {
			return fmt.Errorf("storage: invalid human session %s for host %s", row.ID, hostID)
		}
		seen[row.ID] = true
		if _, err := sessionParams(row.Session); err != nil {
			return err
		}
		if _, err := sessionFactsParams(row); err != nil {
			return err
		}
	}
	return nil
}
