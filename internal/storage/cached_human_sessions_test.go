package storage

import (
	"reflect"
	"testing"
	"time"
)

func TestHumanSessionSnapshotIsolationAndRollback(t *testing.T) {
	store := openTestStore(t)
	first, second := testHost("first"), testHost("second")
	row := factsObservation(first.ID, "SAME", StateDetached)
	other := factsObservation(second.ID, row.ID, StateRunning)
	for _, host := range []Host{first, second} {
		saved := row
		if host.ID == second.ID {
			saved = other
		}
		if err := store.SaveHumanSessions(t.Context(), host, []ObservedSession{saved}); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range [][]ObservedSession{{row, row}, {other}, {{Session: row.Session}}} {
		if err := store.SaveHumanSessions(t.Context(), first, bad); err == nil {
			t.Fatalf("accepted invalid human snapshot: %+v", bad)
		}
	}
	factsSQL(t, store.db, "CREATE TRIGGER reject_snapshot BEFORE UPDATE ON cached_human_sessions BEGIN SELECT RAISE(ABORT, 'fixture'); END")
	updated := first
	updated.LastSeenAt = testTime(time.Hour)
	if err := store.SaveHumanSessions(t.Context(), updated, nil); err == nil {
		t.Fatal("ignored failed replacement")
	}
	if got, err := store.GetHost(t.Context(), first.ID); err != nil || !reflect.DeepEqual(got, first) {
		t.Fatalf("failed replacement changed host: %+v, %v", got, err)
	}
	if got, err := store.LoadHumanSessions(t.Context(), first.ID); err != nil || !reflect.DeepEqual(got, []ObservedSession{row}) {
		t.Fatalf("failed replacement changed snapshot: %+v, %v", got, err)
	}
	factsSQL(t, store.db, "DROP TRIGGER reject_snapshot")
	if err := store.SaveHumanSessions(t.Context(), first, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := store.LoadHumanSessions(t.Context(), second.ID); err != nil || !reflect.DeepEqual(got, []ObservedSession{other}) {
		t.Fatalf("lost second host snapshot: %+v, %v", got, err)
	}
}
