package local

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/release"
)

func fixtureTrial(t *testing.T, u *Updater, phase string) trialRecord {
	t.Helper()
	record := trialRecord{
		UpdateStatus: release.UpdateStatus{Phase: phase, Tag: nextTag},
		From:         image(u.build),
		To:           trialImage{Tag: nextTag, Digest: "1111111111111111111111111111111111111111111111111111111111111111", StateVersion: u.build.StateVersion},
	}
	record.allow(time.Minute)
	if err := writeTrial(u.stateDir, record); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestActiveTrialBlocksAllInstallersEvenIfWatcherLost(t *testing.T) {
	f := newUpdateFixture(t)
	fixtureTrial(t, f.u, armed)
	if err := InstallLocked(f.u.executable, f.u.stateDir, f.u.build.Digest, nil, nil); !errors.Is(err, errUpdateBusy) {
		t.Fatalf("skipped-upload installer should refuse the active trial, got %v", err)
	}
	if installed, err := f.u.Check(t.Context()); installed || err != nil || len(f.paths()) != 0 {
		t.Fatalf("active trial: installed=%v err=%v requests=%v", installed, err, f.paths())
	}
}

func TestInstallerAndUpdaterShareLockThroughDirectorySymlink(t *testing.T) {
	f := newUpdateFixture(t)
	link := filepath.Join(t.TempDir(), "bin")
	if err := os.Symlink(f.u.stateDir, link); err != nil {
		t.Fatal(err)
	}
	lock, err := lockExecutable(f.u.executable)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close() //nolint:errcheck // fixture
	if err := InstallLocked(filepath.Join(link, "mesh"), f.u.stateDir, "", nil, nil); !errors.Is(err, errUpdateBusy) {
		t.Fatalf("installer via symlink did not contend on updater lock: %v", err)
	}
}

func TestClearsAbandonedArmedTrialWithOldImage(t *testing.T) {
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, armed)
	if err := settleTrial(f.u.stateDir, f.u.executable, record); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, trialPath(f.u.stateDir))
	assertBinary(t, f.u.executable, oldBinary)
}

func TestRestoreCopiesAndKeepsPreviousImage(t *testing.T) {
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, rollingBack)
	if err := os.Rename(f.u.executable, f.u.executable+".previous"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.u.executable, []byte("failed executable"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := restorePrevious(f.u.executable, record); err != nil {
			t.Fatal(err)
		}
		assertBinary(t, f.u.executable, oldBinary)
		assertBinary(t, f.u.executable+".previous", oldBinary)
	}
}

func TestRejectedTagIsNotDownloadedAgain(t *testing.T) {
	for _, result := range []string{failed, rolledBack} {
		t.Run(result, func(t *testing.T) {
			f := newUpdateFixture(t)
			record := fixtureTrial(t, f.u, trial)
			if err := finishTrial(f.u.stateDir, record, result, "fixture"); err != nil {
				t.Fatal(err)
			}
			if changed, err := f.u.Check(t.Context()); err != nil || changed {
				t.Fatalf("rejected tag was installed: %v %v", changed, err)
			}
			if got := f.paths(); len(got) != 1 || got[0] != "/latest" {
				t.Fatalf("rejected tag downloaded assets: %v", got)
			}
		})
	}
}

func TestInstalledDigestMustMatchTheUpdatingImage(t *testing.T) {
	f := newUpdateFixture(t)
	f.u.build.Digest = "wrong image"
	if changed, err := f.u.Check(t.Context()); err == nil || changed {
		t.Fatalf("unrelated running image replaced the installed binary: %v %v", changed, err)
	}
	assertAbsent(t, trialPath(f.u.stateDir))
	assertAbsent(t, f.u.executable+".previous")
}

func TestUnreadyBaselineDoesNotPollOrStage(t *testing.T) {
	f := newUpdateFixture(t)
	f.u.ready = func() bool { return false }
	if err := f.u.CanRequest(); !errors.Is(err, errBaselineUnready) {
		t.Fatalf("unready local control accepted an update request: %v", err)
	}
	if installed, err := f.u.Check(t.Context()); installed || !errors.Is(err, errBaselineUnready) || len(f.paths()) != 0 {
		t.Fatalf("unready baseline: installed=%v err=%v requests=%v", installed, err, f.paths())
	}
	assertAbsent(t, trialPath(f.u.stateDir))
}

func TestExpiredRestorationRecordsFailureWhenOriginalUnixDaemonIsUnready(t *testing.T) {
	f := newUpdateFixture(t)
	record := fixtureTrial(t, f.u, rollingBack)
	record.allow(-time.Minute)
	serveFixtureHealth(t, f.u.stateDir, f.u.build, false)
	if err := restartRestored(f.u.stateDir, record); err != nil {
		t.Fatal(err)
	}
	status := Status(f.u.stateDir)
	if status == nil || status.Result != failed || status.Reason != "restored_not_ready" || status.Phase != "" {
		t.Fatalf("restoration result = %+v", status)
	}
	assertBinary(t, f.u.executable, oldBinary)
}

func serveFixtureHealth(t *testing.T, state string, build release.Build, ready bool) {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(state, "daemon.sock"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			replyFixtureHealth(t, conn, build, ready)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
}

func replyFixtureHealth(t *testing.T, conn net.Conn, build release.Build, ready bool) {
	t.Helper()
	defer conn.Close() //nolint:errcheck // fixture connection
	if _, err := protocol.NewReader(conn).ReadFrame(); err != nil {
		t.Error(err)
		return
	}
	frame, err := (protocol.Control{Type: protocol.TypeHostInfoResult, Host: &protocol.HostInfo{Build: &build, Ready: &ready}}).Encode()
	if err != nil {
		t.Error(err)
		return
	}
	if err := protocol.NewWriter(conn).WriteControl(frame); err != nil {
		t.Error(err)
	}
}

func TestRestorationWaitsForOldImageAfterManagerQueuesRestart(t *testing.T) {
	if runtime.GOOS != linuxPlatform {
		t.Skip("systemd request semantics")
	}
	f := newUpdateFixture(t)
	r := fixtureTrial(t, f.u, rollingBack)
	r.allow(10 * time.Second)
	restoreThroughQueuedRestart(t, f, func() error { return restartRestored(f.u.stateDir, r) })
}

// restoreThroughQueuedRestart starts the old daemon only after the service
// manager accepted the restart that restore asked for.
func restoreThroughQueuedRestart(t *testing.T, f *updateFixture, restore func() error) {
	t.Helper()
	manager := t.TempDir()
	jobs := filepath.Join(manager, "jobs")
	t.Setenv("PATH", manager)
	t.Setenv("MESH_FIXTURE_JOBS", jobs)
	const script = `#!/bin/sh
case "$*" in
  '--user reset-failed mesh.service') exit 0 ;;
  '--user --no-block restart mesh.service') printf 'queued\n' > "$MESH_FIXTURE_JOBS" ;;
  *) exit 99 ;;
esac
`
	if err := os.WriteFile(filepath.Join(manager, "systemctl"), []byte(script), 0700); err != nil { //nolint:gosec // test-owned manager fixture
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- restore() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(jobs); err == nil {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("restoration stopped before the manager queued a restart: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("restart was not queued")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status := Status(f.u.stateDir); status == nil || status.Phase != rollingBack {
		t.Fatalf("manager acceptance prematurely finished restoration: %+v", status)
	}
	serveFixtureHealth(t, f.u.stateDir, f.u.build, true)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("restoration did not observe the restarted daemon")
	}
	if status := Status(f.u.stateDir); status == nil || status.Result != rolledBack {
		t.Fatalf("restoration result = %+v", status)
	}
}
