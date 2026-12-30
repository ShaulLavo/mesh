package local

import (
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/worker"
)

var quickTrial = trialTiming{soak: 50 * time.Millisecond, sample: 5 * time.Millisecond}

// A sleeping machine takes no samples. When it wakes after the deadline, the
// watcher's next step is the one tested here.
func TestHealthyDaemonFinishesItsSoakAfterTheDeadline(t *testing.T) {
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, trial)
	record.allow(-time.Minute)
	serveSuccessorHealth(t, f, record)
	if reason := checkTrialHealth(f.u.stateDir, record, quickTrial); reason != "" {
		t.Fatalf("a healthy daemon was refused: %s", reason)
	}
	saved, err := readTrial(f.u.stateDir)
	if err != nil || saved.Healthy.PID != os.Getpid() {
		t.Fatalf("a replaced watcher would not know the healthy daemon: %+v, %v", saved.Healthy, err)
	}
}

func TestOnlyTheSameDaemonKeepsItsHealthyTime(t *testing.T) {
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, trial)
	record.Healthy = healthy{PID: os.Getpid() + 1, Since: awakeNow().Add(-time.Hour)}
	serveSuccessorHealth(t, f, record)
	start := awakeNow()
	if reason := checkTrialHealth(f.u.stateDir, record, quickTrial); reason != "" {
		t.Fatalf("a healthy daemon was refused: %s", reason)
	}
	if awakeNow().Sub(start) < quickTrial.soak {
		t.Fatal("another daemon used the healthy time of the one before")
	}
}

func TestDaemonThatNeverAnswersEndsTheTrialAtTheDeadline(t *testing.T) {
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, trial)
	record.allow(100 * time.Millisecond)
	if reason := checkTrialHealth(f.u.stateDir, record, quickTrial); reason != "readiness_timeout" {
		t.Fatalf("result = %q", reason)
	}
	if !record.expired() {
		t.Fatal("the version was refused before its deadline")
	}
}

func TestActivatedTrialCountsWakingTime(t *testing.T) {
	f := newUpdateFixture(t)
	if installed, err := f.u.Check(t.Context()); !installed || err != nil {
		t.Fatalf("installed=%v err=%v", installed, err)
	}
	record, err := readTrial(f.u.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	budget := updateTiming().deadline
	if left := record.remaining(); left <= budget/2 || left > budget {
		t.Fatalf("the trial has %v of its %v waking time left", left, budget)
	}
	if record.Boot != worker.BootID() {
		t.Fatalf("boot = %q, want %q", record.Boot, worker.BootID())
	}
}

func TestReplacedWatcherKeepsTheDeadline(t *testing.T) {
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, trial)
	record.To.StateVersion++ // a refused migration ends without the service manager
	record.To.Digest = installSuccessor(t, f)
	record.allow(-time.Second)
	replaceWatcher(t, f, record)
	if status := Status(f.u.stateDir); status == nil || status.Result != failed || status.Reason != "after_migration" {
		t.Fatalf("trial result = %+v", status)
	}
}

func TestReplacedWatcherKeepsTheHealthyMinute(t *testing.T) {
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, trial)
	record.To.Digest = installSuccessor(t, f)
	record.allow(-time.Second)
	record.Healthy = healthy{PID: os.Getpid(), Since: awakeNow().Add(-updateTiming().soak)}
	serveSuccessorHealth(t, f, record)
	replaceWatcher(t, f, record)
	if status := Status(f.u.stateDir); status == nil || status.Result != committed {
		t.Fatalf("trial result = %+v", status)
	}
}

func serveSuccessorHealth(t *testing.T, f *updateFixture, record trialRecord) {
	t.Helper()
	build := f.u.build
	build.Digest = record.To.Digest
	serveFixtureHealth(t, f.u.stateDir, build, true)
}

func installSuccessor(t *testing.T, f *updateFixture) string {
	t.Helper()
	if err := os.WriteFile(f.u.executable, []byte("new Mesh executable"), 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := fileDigest(f.u.executable)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// replaceWatcher runs a new watcher on a record whose outcome is already due.
func replaceWatcher(t *testing.T, f *updateFixture, record trialRecord) {
	t.Helper()
	if err := writeTrial(f.u.stateDir, record); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- watchTrial(f.u.stateDir, f.u.executable, nil) }()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the replaced watcher began again")
	}
}

func TestDeadlineOfAnEarlierBootStartsAgain(t *testing.T) {
	timing := trialTiming{deadline: time.Minute, restore: 2 * time.Minute}
	for phase, want := range map[string]time.Duration{armed: timing.deadline, trial: timing.deadline, rollingBack: timing.restore} {
		for _, stale := range []time.Duration{-time.Hour, 100 * time.Hour} {
			record := trialRecord{Boot: "earlier boot", Deadline: awakeNow().Add(stale)}
			record.Phase = phase
			record.allowAfterReboot(timing)
			if left := record.remaining(); left <= want-30*time.Second || left > want || record.Boot != worker.BootID() {
				t.Fatalf("%s: %v left in boot %q, want %v", phase, left, record.Boot, want)
			}
		}
	}
}

func TestRestorationContinuesAfterAReboot(t *testing.T) {
	if runtime.GOOS != linuxPlatform {
		t.Skip("systemd request semantics")
	}
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, rollingBack)
	record.allow(-time.Minute)
	record.Boot = "earlier boot"
	if err := writeTrial(f.u.stateDir, record); err != nil {
		t.Fatal(err)
	}
	restoreThroughQueuedRestart(t, f, func() error { return watchTrial(f.u.stateDir, f.u.executable, nil) })
}
