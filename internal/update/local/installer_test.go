package local

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const installLockedHelper = "MESH_TEST_INSTALL_LOCKED"

// TestInstallLockedHelper becomes the installer's shell.
func TestInstallLockedHelper(t *testing.T) {
	raw := os.Getenv(installLockedHelper)
	if raw == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	t.Fatal(InstallLocked(args[0], args[1], "", os.Stdin, args[2:]))
}

// Bash that reads its script from a file repeats lines after a job with job
// control. scripts/install.sh passes its script as such a file.
func TestInstallLockedRunsEachLineOnce(t *testing.T) {
	script := filepath.Join(t.TempDir(), "script")
	source := "run() { set -m; { cat /dev/null; echo step; } & set +m; wait \"$!\"; }\nrun\n" + strings.Repeat("# padding\n", 200) + "printf '%s\\n' \"$@\"\n"
	if err := os.WriteFile(script, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(script) //nolint:gosec // fixture script
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close() //nolint:errcheck // read-only
	args, err := json.Marshal([]string{filepath.Join(t.TempDir(), "mesh"), t.TempDir(), "first argument", "-second"})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInstallLockedHelper$") //nolint:gosec // this test binary
	command.Env = append(os.Environ(), installLockedHelper+"="+string(args))
	command.Stdin = input
	var problems bytes.Buffer
	command.Stderr = &problems
	output, err := command.Output()
	if err != nil {
		t.Fatalf("installer: %v\n%s%s", err, output, &problems)
	}
	if want := "step\nfirst argument\n-second\n"; string(output) != want {
		t.Fatalf("installer printed %q, want %q", output, want)
	}
}
