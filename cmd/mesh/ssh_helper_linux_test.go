//go:build linux

package main

import (
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/testenv"
)

// Every mesh ssh of a user shares the helper, so it must ask to leave the unit
// that launched it before it takes a command, and for a slice no job owns. When
// the request fails it serves from where it was started.
func TestSSHHelperLeavesItsLauncherBeforeServing(t *testing.T) {
	root := testenv.SocketTempDir(t)
	state := filepath.Join(root, "state")
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close() //nolint:errcheck // readiness only
	var stderr bytes.Buffer
	helper := exec.CommandContext(t.Context(), os.Args[0], "ssh-helper") //nolint:gosec // this test binary
	helper.Env = append(failingBusctlEnvironment(t, root), "MESH_STATE_DIR="+state)
	helper.ExtraFiles = []*os.File{write}
	helper.Stderr = &stderr
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { _ = helper.Process.Kill(); _ = helper.Wait() }
	t.Cleanup(stop)
	_ = write.Close()
	_ = read.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.ReadFull(read, make([]byte, 1)); err != nil {
		t.Fatalf("helper did not become ready: %v", err)
	}
	unit := "mesh-ssh-helper-" + strconv.Itoa(helper.Process.Pid) + ".scope"
	calls, err := os.ReadFile(filepath.Join(root, "busctl.calls")) //nolint:gosec // the path is inside this test's own directory
	if err != nil {
		t.Fatalf("helper was ready before it asked for its own scope: %v", err)
	}
	for _, want := range []string{"StartTransientUnit", unit, "PIDs au 1 " + strconv.Itoa(helper.Process.Pid), "Slice s app.slice"} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("scope request %q is missing %q", calls, want)
		}
	}
	conn, err := net.DialTimeout("unix", filepath.Join(state, "ssh-command.sock"), time.Second)
	if err != nil {
		t.Fatalf("helper does not serve after a failed scope request: %v", err)
	}
	_ = conn.Close()
	stop()
	if !strings.Contains(stderr.String(), "own scope "+unit) {
		t.Errorf("scope failure was not logged: %q", stderr.String())
	}
}
