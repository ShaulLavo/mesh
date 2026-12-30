package wake_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/wake"
)

// After a restart, udev names Mesh's own file as the active one. Writing it anew
// would then drop NamePolicy, and the card gets another name at the next restart.
func TestASecondAllowKeepsMeshsLinkFile(t *testing.T) {
	// No machine has a card with this address, so no card can change here.
	const mac = "02:00:5e:10:00:01"
	allowed := func(t *testing.T) (linkFile, contents string) {
		t.Helper()
		linkFile = wake.UseLinkDir(t, t.TempDir())
		stock := filepath.Join(t.TempDir(), "99-default.link")
		write(t, stock, "[Match]\nOriginalName=*\n\n[Link]\nNamePolicy=keep kernel database onboard slot path\n", 0o600)
		udevNames(t, stock)
		if err := wake.WriteLinkFile(t.Context(), mac, "lan0"); err != nil {
			t.Fatal(err)
		}
		contents = read(t, linkFile)
		if !strings.Contains(contents, "\nNamePolicy=keep kernel database onboard slot path\n") {
			t.Fatalf("first file = %q, want the naming policy", contents)
		}
		udevNames(t, linkFile)
		return linkFile, contents
	}
	t.Run("command that runs under sudo", func(t *testing.T) {
		linkFile, contents := allowed(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("MESH_CONFIG_DIR", t.TempDir())
		t.Setenv("MESH_STATE_DIR", t.TempDir())
		command := cli.NewCommand(cli.Dependencies{})
		command.SetArgs([]string{"wake", "arm", "--mac", mac, "--json"})
		if err := command.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "no interface has MAC "+mac) {
			t.Fatalf("error = %v, want the missing card", err)
		}
		if got := read(t, linkFile); got != contents {
			t.Fatalf("file = %q, want it unchanged: %q", got, contents)
		}
	})
	t.Run("storing it again", func(t *testing.T) {
		linkFile, contents := allowed(t)
		if err := wake.WriteLinkFile(t.Context(), mac, "lan0"); err != nil {
			t.Fatal(err)
		}
		if got := read(t, linkFile); got != contents {
			t.Fatalf("file = %q, want it unchanged: %q", got, contents)
		}
	})
}

// udevNames puts a stand-in for udevadm first on PATH.
func udevNames(t *testing.T, linkFile string) {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "udevadm"), "#!/bin/sh\necho 'ID_NET_LINK_FILE="+linkFile+"'\n", 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func write(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

// read returns nothing for a file that is gone.
func read(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path) //nolint:gosec // the test's own temporary directory
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(contents)
}
