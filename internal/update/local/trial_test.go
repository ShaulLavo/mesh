package local

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/release"
)

func fixtureTrial(t *testing.T, u *Updater, phase string) trialRecord {
	t.Helper()
	record := trialRecord{
		UpdateStatus: release.UpdateStatus{Phase: phase, Tag: nextTag},
		From:         image(u.build),
		To:           trialImage{Tag: nextTag, Digest: "1111111111111111111111111111111111111111111111111111111111111111", StateVersion: u.build.StateVersion},
		Deadline:     time.Now().Add(time.Minute),
	}
	if err := writeTrial(u.stateDir, record); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestActiveTrialBlocksAllInstallersEvenIfWatcherLost(t *testing.T) {
	f := newUpdateFixture(t)
	fixtureTrial(t, f.u, armed)
	if err := InstallLocked(f.u.executable, f.u.stateDir, f.u.build.Digest, nil); !errors.Is(err, errUpdateBusy) {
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
	if err := InstallLocked(filepath.Join(link, "mesh"), f.u.stateDir, "", nil); !errors.Is(err, errUpdateBusy) {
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
