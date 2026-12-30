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

// The daemon would infer domains.json from this address book, and every other
// command would remove the old alias from it.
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
		{name: "broken address book", arguments: "daemon install", launchctl: "0", config: map[string]string{"hosts.json": "{"}, want: "hosts.json"},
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
