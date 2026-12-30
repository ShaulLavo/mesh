package local

import (
	"testing"
	"time"
)

// A sleeping machine takes no samples. When it wakes after the deadline, the
// watcher's next step is the one tested here.
func TestHealthyDaemonFinishesItsSoakAfterTheDeadline(t *testing.T) {
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, trial)
	record.To = image(f.u.build)
	record.Deadline = time.Now().Add(-time.Minute)
	serveFixtureHealth(t, f.u.stateDir, f.u.build, true)
	timing := trialTiming{soak: 50 * time.Millisecond, sample: 5 * time.Millisecond}
	if reason := checkTrialHealth(f.u.stateDir, record, timing); reason != "" {
		t.Fatalf("a healthy daemon was refused: %s", reason)
	}
}
