package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/shaul/mesh/internal/foldertest"
)

// runLocalInstall runs mesh daemon install for a Mac whose launchctl exits with
// status. Without --yes and a terminal it can never reach the installer.
func runLocalInstall(t *testing.T, home, status string) error {
	t.Helper()
	tools := t.TempDir()
	for name, body := range map[string]string{
		"launchctl": "exit " + status,
		"id":        "case \"$1\" in -u) echo 501 ;; -un) echo fixture ;; esac",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // executable fixture in an isolated directory
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("MESH_STATE_DIR", "")
	command := &cobra.Command{}
	command.SetContext(t.Context())
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	return (&application{}).installLocalDaemon(command, "darwin", false, 7337, 2222, "/mesh")
}

func TestDaemonInstallChangesNothingWithoutLogin(t *testing.T) {
	home := t.TempDir()
	before := foldertest.Snapshot(t, home)
	err := runLocalInstall(t, home, "112")
	if err == nil || !strings.Contains(err.Error(), "nobody is logged in as fixture on this Mac's screen") {
		t.Fatalf("error = %v, want a refusal that names the missing login", err)
	}
	if after := foldertest.Snapshot(t, home); after != before {
		t.Fatalf("the refused installation changed the home folder:\n%s\nbefore:\n%s", after, before)
	}
}

func TestDaemonInstallGoesOnWithoutAnAnswerAboutTheLogin(t *testing.T) {
	for _, status := range []string{"0", "1", "125", "127"} {
		err := runLocalInstall(t, t.TempDir(), status)
		if err == nil || !strings.Contains(err.Error(), "interactive terminal") {
			t.Fatalf("launchctl status %s: error = %v, want the question before the installation", status, err)
		}
	}
}
