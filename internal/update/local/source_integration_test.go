//go:build mesh_integration

package local

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFixtureTrialHealthPausePersistsDeadline(t *testing.T) {
	f := newUpdateFixture(t)
	state := f.u.stateDir
	record := fixtureTrial(t, f.u, trial)
	before := record.Deadline
	request := filepath.Join(state, "update", "pause-trial-health")
	waiting := request + ".waiting"
	if err := os.WriteFile(request, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(request)
		_ = os.Remove(waiting)
	})
	done := make(chan error, 1)
	go func() { done <- fixtureTrialHealthPoint(state, &record) }()
	fixtureAcknowledgedPause(t, waiting, done)
	paused, err := readTrial(state)
	if err != nil || paused.Phase != trial || !paused.Deadline.Equal(before) {
		t.Fatalf("expected the unchanged active trial while paused: %v, %v", paused, err)
	}
	if err := os.Remove(waiting); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("fixture watcher did not resume")
	}
	persisted, err := readTrial(state)
	if err != nil || persisted.Phase != trial || !persisted.Deadline.Equal(record.Deadline) || !persisted.Deadline.After(before) {
		t.Fatalf("watcher returned before persisting the resumed trial deadline: %v, %v", persisted, err)
	}
}

func fixtureAcknowledgedPause(t *testing.T, waiting string, done <-chan error) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	limit := time.After(10 * time.Second)
	for {
		if _, err := os.Stat(waiting); err == nil {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("fixture watcher returned before acknowledging its pause: %v", err)
		case <-limit:
			t.Fatal("fixture watcher did not acknowledge its pause")
		case <-tick.C:
		}
	}
}
