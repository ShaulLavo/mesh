package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/foldertest"
	"github.com/shaul/mesh/internal/testenv"
)

const daemonInstallArguments = "MESH_TEST_DAEMON_INSTALL"

// The startup infers domains.json from this address book and removes the old
// alias from it.
const savedAddressBook = `{"version":1,"hosts":[{"id":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","meshIdentity":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","alias":"old-name","endpoint":"ws://test.invalid:7337/mesh"}]}`

func TestDaemonInstallEntry(t *testing.T) {
	if arguments := os.Getenv(daemonInstallArguments); arguments != "" {
		os.Args = append([]string{"mesh"}, strings.Fields(arguments)...)
		dependencies := commandDependencies()
		dependencies.GOOS = "darwin"
		clientMain(dependencies)
		os.Exit(0)
	}
	const refusal = "nobody is logged in as fixture on this Mac's screen"
	for _, tt := range []struct {
		name, arguments string
		launchctl       string            // its exit status
		config          map[string]string // replaces files in ~/.config/mesh
		want            string
		changesHome     bool
	}{
		{name: "no login", arguments: "daemon install", launchctl: "112", want: refusal},
		{name: "no login, flags in between", arguments: "--leave-key none daemon --leave-key none install", launchctl: "112", want: refusal},
		{name: "no login, broken policy", arguments: "daemon install", launchctl: "112", config: map[string]string{"domains.json": "{"}, want: refusal},
		{name: "broken policy", arguments: "daemon install", launchctl: "0", config: map[string]string{"domains.json": "{"}, want: "domain policy"},
		{name: "broken address book", arguments: "daemon install", launchctl: "0", config: map[string]string{"hosts.json": "{"}, want: "hosts.json", changesHome: true},
		{name: "help", arguments: "daemon install --help", launchctl: "112", want: "Install the service that runs this machine's daemon"},
		{name: "wrong flag", arguments: "daemon install --wrong", launchctl: "112", want: "--wrong"},
		// Without --yes and a terminal, these stop before the installer.
		{name: "login", arguments: "daemon install", launchctl: "0", want: "interactive terminal", changesHome: true},
		{name: "launchctl fails", arguments: "daemon install", launchctl: "1", want: "interactive terminal", changesHome: true},
		{name: "launchctl refuses a user", arguments: "daemon install", launchctl: "125", want: "interactive terminal", changesHome: true},
		{name: "launchctl is missing", arguments: "daemon install", launchctl: "127", want: "interactive terminal", changesHome: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := addressBookHome(t, tt.config)
			before := foldertest.Snapshot(t, home)
			output := runDaemonInstallEntry(t, home, tt.arguments, tt.launchctl)
			if !strings.Contains(output, tt.want) {
				t.Fatalf("output does not contain %q:\n%s", tt.want, output)
			}
			after := foldertest.Snapshot(t, home)
			if changed := after != before; changed != tt.changesHome {
				t.Fatalf("changed the home folder: %t, want %t:\n%s\nbefore:\n%s", changed, tt.changesHome, after, before)
			}
		})
	}
}

func addressBookHome(t *testing.T, replaced map[string]string) string {
	t.Helper()
	home := t.TempDir()
	config := filepath.Join(home, ".config", "mesh")
	if err := os.MkdirAll(config, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"hosts.json": savedAddressBook}
	maps.Copy(files, replaced)
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(config, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// runDaemonInstallEntry runs this test binary as mesh on a Mac.
func runDaemonInstallEntry(t *testing.T, home, arguments, launchctl string) string {
	t.Helper()
	tools := t.TempDir()
	for name, body := range map[string]string{
		"launchctl": "exit " + launchctl,
		"id":        `case "$1" in -u) echo 501 ;; -un) echo fixture ;; esac`,
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // executable fixture in an isolated directory
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := exec.CommandContext(t.Context(), executable, "-test.run=^TestDaemonInstallEntry$") //nolint:gosec // this test binary as an isolated mesh
	run.Env = append(testenv.ForProcess(home), daemonInstallArguments+"="+arguments, "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := run.CombinedOutput()
	if succeeded := err == nil; succeeded != strings.HasSuffix(arguments, "--help") {
		t.Fatalf("mesh %s: %v\n%s", arguments, err, output)
	}
	// The error box wraps long lines.
	return strings.Join(strings.Fields(string(output)), " ")
}

// The new daemon would exit for the same reason, so the installer must leave the
// one that works alone.
func TestDaemonInstallKeepsServiceWhenPolicyCannotBeSaved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only folder")
	}
	mesh := buildMeshTestBinary(t)
	for _, tt := range []struct {
		name  string
		block func(config string) error
		want  string
	}{
		{"read-only folder", func(config string) error { return os.Chmod(config, 0o500) }, "permission denied"}, //nolint:gosec // the owner may still search the folder
		{"shared lock", func(config string) error {
			lock := filepath.Join(config, ".domains.lock")
			if err := os.WriteFile(lock, nil, 0o600); err != nil {
				return err
			}
			// Set the mode itself: a strict umask would otherwise keep the lock private.
			return os.Chmod(lock, 0o644) //nolint:gosec // the policy refuses a lock that others can read
		}, "private"},
	} {
		for _, arguments := range []string{"daemon install", "daemon install --yes"} {
			t.Run(tt.name+"/"+arguments, func(t *testing.T) {
				home := addressBookHome(t, nil)
				config := filepath.Join(home, ".config", "mesh")
				installed := installedServiceFiles(t, home)
				if err := tt.block(config); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(config, 0o700) }) //nolint:gosec // private folder, so that the test can remove it
				output, calls := runDaemonInstall(t, mesh, home, arguments)
				if !strings.Contains(output, "initialize deployment policy") || !strings.Contains(output, tt.want) {
					t.Fatalf("output does not give the reason %q:\n%s", tt.want, output)
				}
				if calls != "" {
					t.Fatalf("the refused installation asked the service manager:\n%s", calls)
				}
				for path, content := range installed {
					if after, err := os.ReadFile(path); err != nil || string(after) != content { //nolint:gosec // fixture file beneath t.TempDir
						t.Fatalf("the refused installation changed %s: %v", path, err)
					}
				}
			})
		}
	}
}

func installedServiceFiles(t *testing.T, home string) map[string]string {
	t.Helper()
	files := map[string]string{
		filepath.Join(home, ".local", "bin", "mesh"):                              "the binary that works",
		filepath.Join(home, ".config", "systemd", "user", "mesh.service"):         "the service that works",
		filepath.Join(home, "Library", "LaunchAgents", "dev.shaulavo.mesh.plist"): "the service that works",
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil { //nolint:gosec // the fixture stands in for an executable
			t.Fatal(err)
		}
	}
	return files
}

// runDaemonInstall runs the built mesh for this system with stand-ins for its
// service manager. It returns their calls without the login check.
func runDaemonInstall(t *testing.T, mesh, home, arguments string) (output, calls string) {
	t.Helper()
	tools := t.TempDir()
	log := filepath.Join(tools, "calls")
	for _, name := range []string{"launchctl", "systemctl", "loginctl"} {
		body := "#!/bin/sh\ncase \"$*\" in 'print gui/'*/*) ;; 'print gui/'*) exit 0 ;; show-user*) echo Linger=yes ;; esac\necho \"" + name + " $*\" >>'" + log + "'\n"
		if err := os.WriteFile(filepath.Join(tools, name), []byte(body), 0o700); err != nil { //nolint:gosec // executable fixture in an isolated directory
			t.Fatal(err)
		}
	}
	run := exec.CommandContext(t.Context(), mesh, strings.Fields(arguments)...) //nolint:gosec // built mesh with fixture arguments
	run.Env = []string{"HOME=" + home, "PATH=" + tools + ":/usr/bin:/bin"}
	combined, err := run.CombinedOutput()
	if err == nil {
		t.Fatalf("mesh %s succeeded:\n%s", arguments, combined)
	}
	recorded, err := os.ReadFile(log) //nolint:gosec // fixture call log beneath t.TempDir
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	// The error box wraps long lines.
	return strings.Join(strings.Fields(string(combined)), " "), string(recorded)
}
