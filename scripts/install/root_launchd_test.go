package install

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/foldertest"
)

func TestRootDarwinInstallerActivatesLikeTheEmbeddedOne(t *testing.T) {
	for _, tt := range []struct {
		name, mode, problem                                     string
		removal, failures                                       int
		installed, binaryChanged                                bool
		wantBootstraps, wantBootouts, wantWaits, wantKickstarts int
	}{
		{name: "launchd refuses while the old job is torn down", removal: 3, failures: 2, wantBootstraps: 3, wantBootouts: 1, wantWaits: 5},
		{name: "launchd kills the old daemon after its exit timeout", removal: 24, failures: 2, wantBootstraps: 3, wantBootouts: 1, wantWaits: 26},
		{name: "launchd never accepts the job", mode: "bootstrap-fails", problem: "Bootstrap failed: 5: fixture input/output error", wantBootstraps: 40, wantBootouts: 1, wantWaits: 39},
		{name: "a new binary keeps the job loaded", installed: true, binaryChanged: true, mode: "bootstrap-fails", wantKickstarts: 1},
		{name: "nothing changed", installed: true, mode: "bootstrap-fails"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newInstallerDefaultsFixture(t, "darwin")
			if tt.installed {
				f.installRoot(t)
			}
			if tt.binaryChanged {
				f.write(t, filepath.Join(f.home, ".local", "bin", "mesh"), "#!/bin/sh\nexit 0\n")
			}
			launchd := f.loadDarwinJob(t, tt.mode, tt.removal, tt.failures)

			output, err := f.runRoot(t, false, false)
			if tt.problem == "" && err != nil {
				t.Fatalf("installer failed: %v\n%s", err, output)
			}
			if tt.problem != "" && (err == nil || !strings.Contains(output, tt.problem)) {
				t.Fatalf("want a failure that contains %q; got %v\n%s", tt.problem, err, output)
			}
			calls, err := os.ReadFile(filepath.Join(launchd, "calls")) //nolint:gosec // fixture call log beneath t.TempDir
			if err != nil {
				t.Fatal(err)
			}
			counts := make(map[string]int)
			for line := range strings.SplitSeq(string(calls), "\n") {
				command, _, _ := strings.Cut(line, " ")
				counts[command]++
			}
			restarts := strings.Count(string(calls), "kickstart -k gui/501/dev.shaulavo.mesh\n")
			if restarts != tt.wantKickstarts || counts["kickstart"] != restarts {
				t.Fatalf("%d restarts of the loaded job, want %d:\n%s", restarts, tt.wantKickstarts, calls)
			}
			if counts["bootstrap"] != tt.wantBootstraps || counts["bootout"] != tt.wantBootouts || counts["sleep"] != tt.wantWaits {
				t.Fatalf("bootstrap %d, bootout %d, sleep %d; want %d, %d, %d:\n%s", counts["bootstrap"], counts["bootout"], counts["sleep"], tt.wantBootstraps, tt.wantBootouts, tt.wantWaits, calls)
			}
			_, loadedErr := os.Stat(filepath.Join(launchd, "loaded"))
			_, markerErr := os.Stat(filepath.Join(f.home, ".local", "state", "mesh", "activation.pending"))
			if failed := tt.problem != ""; os.IsNotExist(loadedErr) != failed || os.IsNotExist(markerErr) == failed {
				t.Fatalf("after failure=%t: loaded: %v, retry marker: %v", failed, loadedErr, markerErr)
			}
		})
	}
}

// The daemon ends its mesh ssh commands before it exits. An installer that is
// one of them must still load the job it has just removed.
func TestDarwinInstallersFinishWhenTheDaemonEndsThem(t *testing.T) {
	for name, install := range map[string]func(installerDefaultsFixture) (string, error){
		"embedded": func(f installerDefaultsFixture) (string, error) { return f.run(t, false) },
		"root":     func(f installerDefaultsFixture) (string, error) { return f.runRoot(t, false, false) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newInstallerDefaultsFixture(t, "darwin")
			launchd := f.loadDarwinJob(t, "daemon-ends-installer", 3, 2)
			output, err := install(f)
			if err == nil {
				t.Fatalf("the installer was not ended:\n%s", output)
			}
			if _, err := os.Stat(filepath.Join(launchd, "loaded")); err != nil {
				t.Fatalf("the job stayed unloaded: %v\n%s", err, output)
			}
			if _, err := os.Stat(filepath.Join(f.home, ".local", "state", "mesh", "activation.pending")); !os.IsNotExist(err) {
				t.Fatalf("the finished activation kept its retry marker: %v", err)
			}
		})
	}
}

// Without a login on the Mac's screen, launchd has no domain that takes the job.
// Root has none either, and what it leaves behind would block the right user.
func TestDarwinInstallersChangeNothingWithoutLogin(t *testing.T) {
	for _, user := range []fixtureUser{
		{name: "fixture", uid: "501", launchctlMode: "no-login"},
		{name: "root", uid: "0", launchctlMode: "root"},
	} {
		for _, home := range []string{"empty", "existing"} {
			t.Run("embedded/"+user.name+"/"+home, func(t *testing.T) {
				output := refuseWithoutLogin(t, user, home, 1, func(f installerDefaultsFixture) (string, error) { return f.run(t, false) })
				if !strings.Contains(output, "MESH_BOOTSTRAP_ERROR=no_gui_login\n") {
					t.Fatalf("no error code for mesh add:\n%s", output)
				}
			})
			t.Run("root/"+user.name+"/"+home, func(t *testing.T) {
				refuseWithoutLogin(t, user, home, 1, func(f installerDefaultsFixture) (string, error) { return f.runRootBeforeDownload(t) })
			})
		}
	}
}

func TestRootDarwinInstallerRechecksLoginAfterDownload(t *testing.T) {
	user := fixtureUser{name: "fixture", uid: "501", launchctlMode: "bootstrap-fails"}
	for _, home := range []string{"empty", "existing"} {
		refuseWithoutLogin(t, user, home, 2, func(f installerDefaultsFixture) (string, error) {
			f.write(t, filepath.Join(f.tools, "cp"), `#!/bin/sh
set -eu
/bin/cp "$@"
case "$1" in
  *.tar.gz) : >"$LAUNCHCTL_FIXTURE/logged-out" ;;
esac
`)
			return f.runRoot(t, false, false)
		})
	}
}

func TestRootDarwinClientOnlyInstallerNeedsNoLogin(t *testing.T) {
	f := newInstallerDefaultsFixture(t, "darwin")
	launchd := f.loadDarwinJob(t, "no-login", 0, 0)
	if output, err := f.runRoot(t, false, true); err != nil {
		t.Fatalf("client-only install: %v\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".local", "bin", "mesh")); err != nil {
		t.Fatalf("missing client: %v", err)
	}
	checkNoPendingActivation(t, f)
	if _, err := os.Stat(filepath.Join(launchd, "calls")); !os.IsNotExist(err) {
		t.Fatalf("client-only install reached launchctl: %v", err)
	}
}

// runRootBeforeDownload runs install.sh and fails the test when it starts a download.
func (f installerDefaultsFixture) runRootBeforeDownload(t *testing.T) (string, error) {
	t.Helper()
	f.write(t, filepath.Join(f.tools, "curl"), "#!/bin/sh\necho \"curl $*\" >>\"$INSTALL_LOG\"\nexit 1\n")
	output, err := f.runRoot(t, false, false, "MESH_RELEASE_DIR=")
	if log, logErr := os.ReadFile(f.log); !os.IsNotExist(logErr) {
		t.Fatalf("the installer started a download before it refused: %q, %v", log, logErr)
	}
	return output, err
}

type fixtureUser struct{ name, uid, launchctlMode string }

// refuseWithoutLogin runs an installer for a user without a login on the screen
// and compares the whole home folder. It returns the installer's output.
func refuseWithoutLogin(t *testing.T, user fixtureUser, home string, wantChecks int, install func(installerDefaultsFixture) (string, error)) string {
	t.Helper()
	f := newInstallerDefaultsFixture(t, "darwin")
	f.writeHome(t, home)
	f.write(t, filepath.Join(f.tools, "id"), "#!/bin/sh\ncase \"$1\" in -u) echo "+user.uid+" ;; -un) echo "+user.name+" ;; esac\n")
	launchd := f.loadDarwinJob(t, user.launchctlMode, 0, 0)
	before := foldertest.Snapshot(t, f.home)
	output, err := install(f)
	if err == nil || !strings.Contains(output, "nobody is logged in as "+user.name+" on this Mac's screen") {
		t.Errorf("want a refusal that names the missing login; got %v\n%s", err, output)
	}
	calls, err := os.ReadFile(filepath.Join(launchd, "calls")) //nolint:gosec // fixture call log beneath t.TempDir
	want := strings.Repeat("print gui/"+user.uid+"\n", wantChecks)
	if err != nil || string(calls) != want {
		t.Errorf("launchctl calls = %q, %v; want %q", calls, err, want)
	}
	if after := foldertest.Snapshot(t, f.home); after != before {
		t.Errorf("the refused installation changed the home folder:\n%s\nbefore:\n%s", after, before)
	}
	return output
}

// writeHome makes the home folder. An existing one has permissions that the
// installers would change.
func (f installerDefaultsFixture) writeHome(t *testing.T, kind string) {
	t.Helper()
	if err := os.MkdirAll(f.home, 0700); err != nil {
		t.Fatal(err)
	}
	if kind == "empty" {
		return
	}
	for _, directory := range []string{".local/bin", ".local/state/mesh", "Library/LaunchAgents"} {
		if err := os.MkdirAll(filepath.Join(f.home, directory), 0755); err != nil { //nolint:gosec // the test needs permissions that the installer tightens
			t.Fatal(err)
		}
	}
	f.write(t, filepath.Join(f.home, ".local", "bin", "mesh"), "the installed binary")
	f.write(t, filepath.Join(f.home, "Library", "LaunchAgents", "dev.shaulavo.mesh.plist"), "the installed service file")
}

// Only launchd's answer that the domain does not exist stops an installation.
func TestDarwinInstallersGoOnWithoutAnAnswerAboutTheLogin(t *testing.T) {
	for name, install := range map[string]func(installerDefaultsFixture) (string, error){
		"embedded": func(f installerDefaultsFixture) (string, error) { return f.run(t, false) },
		"root":     func(f installerDefaultsFixture) (string, error) { return f.runRoot(t, false, false) },
	} {
		for _, mode := range []string{"no-answer", "root"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := newInstallerDefaultsFixture(t, "darwin")
				launchd := f.loadDarwinJob(t, mode, 0, 0)
				if output, err := install(f); err != nil {
					t.Fatalf("install: %v\n%s", err, output)
				}
				if _, err := os.Stat(filepath.Join(launchd, "loaded")); err != nil {
					t.Fatalf("the job is not loaded: %v", err)
				}
			})
		}
	}
}

// People download install.sh alone, so it holds a copy of the check.
func TestRootInstallerHasTheSameLoginCheck(t *testing.T) {
	root, err := os.ReadFile("../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, check, found := strings.Cut(guiLogin, "\n\n")
	if !found || !strings.Contains(string(root), check) {
		t.Fatal("scripts/install.sh does not contain scripts/install/login.sh; copy it there")
	}
}

// Nobody sees the output of an installer that the daemon has ended.
func TestDarwinInstallerRecordsFailureAfterTheDaemonEndsIt(t *testing.T) {
	f := newInstallerDefaultsFixture(t, "darwin")
	f.loadDarwinJob(t, "daemon-ends-installer", 0, 1000)
	if output, err := f.run(t, false); err == nil {
		t.Fatalf("the installer was not ended:\n%s", output)
	}
	log, err := os.ReadFile(filepath.Join(f.home, ".local", "state", "mesh", "daemon.err.log")) //nolint:gosec // log beneath t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "mesh installer: launchctl bootstrap failed") || strings.Count(string(log), "\n") != 1 {
		t.Fatalf("daemon.err.log = %q, want one line with the reason", log)
	}
}

func (f installerDefaultsFixture) installRoot(t *testing.T) {
	t.Helper()
	if output, err := f.runRoot(t, false, false); err != nil {
		t.Fatalf("first installation: %v\n%s", err, output)
	}
}

// loadDarwinJob puts launchctlFixture with a loaded job in place of launchctl
// and returns its state directory.
func (f installerDefaultsFixture) loadDarwinJob(t *testing.T, mode string, removal, failures int) string {
	t.Helper()
	launchd := t.TempDir()
	f.write(t, filepath.Join(f.tools, "launchctl"), launchctlFixture)
	f.write(t, filepath.Join(f.tools, "sleep"), "#!/bin/sh\nprintf 'sleep %s\\n' \"$*\" >>\"$LAUNCHCTL_FIXTURE/calls\"\n")
	for name, content := range map[string]string{
		"loaded": "", "other-removal": "0", "removal": strconv.Itoa(removal), "failures": strconv.Itoa(failures),
	} {
		f.write(t, filepath.Join(launchd, name), content)
	}
	t.Setenv("LAUNCHCTL_FIXTURE", launchd)
	t.Setenv("LAUNCHCTL_MODE", mode)
	return launchd
}
