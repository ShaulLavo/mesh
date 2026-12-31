package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// Each archive reports its own version even when a later installer starts it.
func (f installerDefaultsFixture) binary() string {
	command := Command(f.goos, `"$script"`)
	return strings.NewReplacer("@COMMAND@", strings.Join(command, " "), "@VERSION@", f.version).Replace(installFixtureBinary)
}

const installFixtureBinary = `#!/bin/sh
set -eu
case "$*" in
  'install-locked '*) shift 4; script=$(cat); exec @COMMAND@ "$@" ;;
  --version) echo '@VERSION@' ;;
  'device approve '*) printf '{"changed":false}\n' ;;
  'daemon prepare-updates '*|'daemon installation-check '*)
    printf 'retired helper command: %s\n' "$*" >> "$INSTALL_LOG"
    exit 99 ;;
esac
`

type installerDefaultsFixture struct {
	home, tools, log, active string
	goos, version            string
}

func newInstallerDefaultsFixture(t *testing.T, goos string) installerDefaultsFixture {
	t.Helper()
	root := t.TempDir()
	f := installerDefaultsFixture{home: filepath.Join(root, "home"), tools: filepath.Join(root, "tools"), log: filepath.Join(root, "log"), active: filepath.Join(root, "active"), goos: goos, version: "v0.1.400"}
	if err := os.MkdirAll(f.tools, 0700); err != nil {
		t.Fatal(err)
	}
	f.write(t, filepath.Join(f.tools, "id"), "#!/bin/sh\ncase \"$1\" in -u) echo 501 ;; -un) echo fixture ;; esac\n")
	f.write(t, filepath.Join(f.tools, "loginctl"), "#!/bin/sh\ncase \"$*\" in *--value*) echo yes ;; *) echo Linger=yes ;; esac\n")
	f.write(t, filepath.Join(f.tools, "sleep"), "#!/bin/sh\nexit 0\n")
	f.write(t, filepath.Join(f.tools, "systemctl"), `#!/bin/sh
set -eu
case "$*" in
  '--user is-active '*) test -f "$INSTALL_ACTIVE" ;;
  '--user start mesh.service'|'--user restart mesh.service')
    test "${FAIL_ACTIVATION:-0}" != 1
    "$HOME/.local/bin/mesh" --version >> "$INSTALL_LOG"
    touch "$INSTALL_ACTIVE" ;;
esac
`)
	f.write(t, filepath.Join(f.tools, "launchctl"), `#!/bin/sh
set -eu
case "$1" in
  print)
    case "$2" in
      gui/501|user/501) exit 0 ;;
      gui/501/dev.shaulavo.mesh) test -f "$INSTALL_ACTIVE" ;;
      *) exit 113 ;;
    esac ;;
  bootstrap|kickstart)
    test "${FAIL_ACTIVATION:-0}" != 1
    "$HOME/.local/bin/mesh" --version >> "$INSTALL_LOG"
    touch "$INSTALL_ACTIVE" ;;
  bootout) rm -f "$INSTALL_ACTIVE" ;;
esac
`)
	return f
}

func (f installerDefaultsFixture) write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0700); err != nil { //nolint:gosec // executable installer fixture in an isolated directory
		t.Fatal(err)
	}
}

func (f installerDefaultsFixture) run(t *testing.T, failActivation bool) (string, error) {
	t.Helper()
	service, err := RenderService(f.goos, ServiceOptions{DaemonPort: 8444, SSHPort: 2223, WebSocketPath: "/custom"})
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(filepath.Dir(f.home), "upload")
	f.write(t, source, f.binary())
	script, _ := Script(f.goos)
	command := Command(f.goos, script, source, "8444", "2223", "/custom", base64.StdEncoding.EncodeToString([]byte("fixture-key")), base64.StdEncoding.EncodeToString([]byte(service)))
	run := exec.CommandContext(t.Context(), command[0], command[1:]...) //nolint:gosec // embedded installer and isolated test arguments
	run.Env = append(os.Environ(), "HOME="+f.home, "PATH="+f.tools+string(os.PathListSeparator)+os.Getenv("PATH"), "INSTALL_LOG="+f.log, "INSTALL_ACTIVE="+f.active, fmt.Sprintf("FAIL_ACTIVATION=%d", boolToInstallInt(failActivation)))
	return f.output(run)
}

// output runs an installer in its own process group, as a mesh ssh command has
// one, and stores the group's ID where a launchctl stand-in can read it.
func (f installerDefaultsFixture) output(run *exec.Cmd) (string, error) {
	var output bytes.Buffer
	run.Stdout, run.Stderr = &output, &output
	run.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	group := filepath.Join(filepath.Dir(f.home), "installer-group")
	run.Env = append(run.Env, "INSTALLER_GROUP="+group)
	if err := run.Start(); err != nil {
		return "", fmt.Errorf("start installer: %w", err)
	}
	writeErr := os.WriteFile(group, []byte(strconv.Itoa(run.Process.Pid)), 0600)
	err := run.Wait()
	return output.String(), errors.Join(err, writeErr)
}

func TestInstallersStartDaemonWithoutHelper(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newInstallerDefaultsFixture(t, goos)
			if output, err := f.run(t, false); err != nil {
				t.Fatalf("install: %v\n%s", err, output)
			}
			checkDaemonStarts(t, f, f.version)
		})
	}
}

func TestInstallersRetainPendingMarkerUntilDaemonStarts(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			f := newInstallerDefaultsFixture(t, goos)
			checkActivationRetry(t, f, func(failed bool) (string, error) { return f.run(t, failed) })
		})
	}
}

func checkActivationRetry(t *testing.T, f installerDefaultsFixture, run func(bool) (string, error)) {
	t.Helper()
	if output, err := run(true); err == nil {
		t.Fatalf("failed activation was accepted: %s", output)
	}
	marker := filepath.Join(f.home, ".local", "state", "mesh", "activation.pending")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("failed activation cleared retry marker: %v", err)
	}
	if _, err := os.Stat(f.log); !os.IsNotExist(err) {
		t.Fatalf("failed activation started a service or invoked a retired helper: %v", err)
	}
	if output, err := run(false); err != nil {
		t.Fatalf("retry activation: %v\n%s", err, output)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("successful activation retained retry marker: %v", err)
	}
	checkDaemonStarts(t, f, f.version)
}

func checkDaemonStarts(t *testing.T, f installerDefaultsFixture, versions ...string) {
	t.Helper()
	log, err := os.ReadFile(f.log)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(versions, "\n") + "\n"; string(log) != want {
		t.Fatalf("daemon starts = %q, want %q", log, want)
	}
}

func (f installerDefaultsFixture) rootRelease(t *testing.T) string {
	t.Helper()
	directory := filepath.Join(filepath.Dir(f.home), "release")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	architecture := "amd64"
	if f.goos == "darwin" {
		architecture = "arm64"
	}
	name := "mesh_" + f.goos + "_" + architecture + ".tar.gz"
	path := filepath.Join(directory, name)
	file, err := os.Create(path) //nolint:gosec // path is an archive fixture inside the test directory
	if err != nil {
		t.Fatal(err)
	}
	compressed := gzip.NewWriter(file)
	archive := tar.NewWriter(compressed)
	binary := []byte(f.binary())
	if err := archive.WriteHeader(&tar.Header{Name: "mesh", Size: int64(len(binary)), Mode: 0700}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(binary); err != nil {
		t.Fatal(err)
	}
	for _, close := range []func() error{archive.Close, compressed.Close, file.Close} {
		if err := close(); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path) //nolint:gosec // checksum the archive fixture just created
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, filepath.Join(directory, "checksums.txt"), fmt.Sprintf("%x  %s\n", sha256.Sum256(data), name))
	osName := "Linux"
	if f.goos == "darwin" {
		osName = "Darwin"
	}
	f.write(t, filepath.Join(f.tools, "uname"), fmt.Sprintf("#!/bin/sh\ncase \"$1\" in -s) echo %s ;; -m) echo %s ;; esac\n", osName, architecture))
	return directory
}

func (f installerDefaultsFixture) runRoot(t *testing.T, failActivation bool, clientOnly bool, environment ...string) (string, error) {
	t.Helper()
	release := f.rootRelease(t)
	assets, err := filepath.Abs("assets")
	if err != nil {
		t.Fatal(err)
	}
	run := exec.CommandContext(t.Context(), "/bin/sh", "../install.sh")
	run.Env = append(os.Environ(), "HOME="+f.home, "PATH="+f.tools+string(os.PathListSeparator)+os.Getenv("PATH"), "INSTALL_LOG="+f.log, "INSTALL_ACTIVE="+f.active, "MESH_INSTALL_YES=1", "MESH_VERSION="+f.version, "MESH_RELEASE_DIR="+release, "MESH_SERVICE_ASSET_DIR="+assets, fmt.Sprintf("FAIL_ACTIVATION=%d", boolToInstallInt(failActivation)), fmt.Sprintf("MESH_SKIP_SERVICE=%d", boolToInstallInt(clientOnly)))
	run.Env = append(run.Env, environment...)
	return f.output(run)
}

func boolToInstallInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func TestRootInstallerRetriesFailedActivationAndKeepsRunningDaemon(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) { checkRootInstallerActivation(t, goos) })
	}
}

func checkRootInstallerActivation(t *testing.T, goos string) {
	t.Helper()
	f := newInstallerDefaultsFixture(t, goos)
	checkActivationRetry(t, f, func(failed bool) (string, error) { return f.runRoot(t, failed, false) })
	if output, err := f.runRoot(t, false, false); err != nil {
		t.Fatalf("unchanged root installation: %v\n%s", err, output)
	}
	checkDaemonStarts(t, f, f.version)
}

func TestRootInstallerActivatesClientOnlyUpgradeOnce(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) { checkClientOnlyUpgrade(t, goos) })
	}
}

func checkClientOnlyUpgrade(t *testing.T, goos string) {
	t.Helper()
	f := newInstallerDefaultsFixture(t, goos)
	f.installRoot(t)
	first := f.version
	f.version = "v0.1.401"
	if output, err := f.runRoot(t, false, true, "MESH_BIN_DIR="+t.TempDir()); err != nil {
		t.Fatalf("separate client: %v\n%s", err, output)
	}
	checkNoPendingActivation(t, f)
	if output, err := f.runRoot(t, false, true); err != nil {
		t.Fatalf("client-only upgrade: %v\n%s", err, output)
	}
	installed, err := os.ReadFile(filepath.Join(f.home, ".local", "bin", "mesh")) //nolint:gosec // executable in the fixture home
	if err != nil || string(installed) != f.binary() {
		t.Fatalf("client-only install did not publish %s: %v", f.version, err)
	}
	checkDaemonStarts(t, f, first)

	f.installRoot(t)
	checkDaemonStarts(t, f, first, f.version)
	checkNoPendingActivation(t, f)
	f.installRoot(t)
	checkDaemonStarts(t, f, first, f.version)
}

func checkNoPendingActivation(t *testing.T, f installerDefaultsFixture) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.home, ".local", "state", "mesh", "activation.pending")); !os.IsNotExist(err) {
		t.Fatalf("unexpected pending activation: %v", err)
	}
}

func TestRootClientOnlyInstallerDoesNotStartServices(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) { checkRootClientOnlyInstaller(t, goos) })
	}
}

func checkRootClientOnlyInstaller(t *testing.T, goos string) {
	t.Helper()
	f := newInstallerDefaultsFixture(t, goos)
	if output, err := f.runRoot(t, false, true); err != nil {
		t.Fatalf("client-only install: %v\n%s", err, output)
	}
	if _, err := os.Stat(f.log); !os.IsNotExist(err) {
		t.Fatalf("client-only install reached a service: %v", err)
	}
	checkNoPendingActivation(t, f)
}

func assertDarwinInstallerInteractivePlist(
	t *testing.T,
	run func(t *testing.T, f installerDefaultsFixture) (string, error),
) {
	t.Helper()
	f := newInstallerDefaultsFixture(t, "darwin")
	if output, err := run(t, f); err != nil {
		t.Fatalf("install: %v\n%s", err, output)
	}
	plistPath := filepath.Join(f.home, "Library", "LaunchAgents", "dev.shaulavo.mesh.plist")
	data, err := os.ReadFile(plistPath) //nolint:gosec // plist written inside t.TempDir by installer fixture
	if err != nil {
		t.Fatalf("read installed plist: %v", err)
	}
	got, ok := plistTopLevelString(t, string(data), "ProcessType")
	if !ok || got != "Interactive" {
		t.Fatalf("installed plist ProcessType = %q (present=%t), want %q:\n%s", got, ok, "Interactive", data)
	}
}

func TestDarwinInstallersWriteInteractiveProcessTypePlist(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, f installerDefaultsFixture) (string, error)
	}{
		{
			name: "remote",
			run:  func(t *testing.T, f installerDefaultsFixture) (string, error) { return f.run(t, false) },
		},
		{
			name: "root",
			run:  func(t *testing.T, f installerDefaultsFixture) (string, error) { return f.runRoot(t, false, false) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertDarwinInstallerInteractivePlist(t, tc.run)
		})
	}
}
