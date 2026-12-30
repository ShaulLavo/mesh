package cli

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"

	meshdaemon "github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/wake"
)

// "arm" once turned waking off first, which threw away the settings it was
// about to look at.
func TestPrivilegedWakeCommandOnlyConfiguresWhatItsNameSays(t *testing.T) {
	var macs []string
	command := privilegedWakeCommand("arm", "", func(_ context.Context, mac string) (wake.ArmState, error) {
		macs = append(macs, mac)
		return wake.ArmState{Device: "lan0", Armed: true, Persisted: true, Notes: []string{"Mesh left a file in place."}}, nil
	})
	var stdout, stderr strings.Builder
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"--mac", "c8:7f:54:56:f7:47"})
	if err := command.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(macs) != 1 || macs[0] != "c8:7f:54:56:f7:47" {
		t.Fatalf("configured %q, want the one card once", macs)
	}
	if stdout.String() != "lan0 armed=true persisted=true\n" || stderr.String() != "Note: Mesh left a file in place.\n" {
		t.Fatalf("stdout=%q stderr=%q", &stdout, &stderr)
	}
}

// What stays behind after "wake deny" is for the user to know as well.
func TestWakeDenyPrintsWhatMeshLeftInPlace(t *testing.T) {
	stateDir := compactSocketTempDir(t)
	t.Setenv("MESH_STATE_DIR", stateDir)
	listener, err := net.Listen("unix", meshdaemon.SocketPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close() //nolint:errcheck // test resource cleanup
	done := make(chan error, 1)
	go func() {
		_, err := serveWakePermissionRequest(listener)
		done <- err
	}()
	_, stderr, err := executeCommand(t, Dependencies{
		ArmWake: func(context.Context, io.Writer, bool) (wake.ArmState, bool, error) {
			return wake.ArmState{Device: "lan0", Notes: []string{"Mesh left a file in place."}}, true, nil
		},
	}, "wake", "deny")
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "Note: Mesh left a file in place.\n") {
		t.Fatalf("stderr = %q, want the note", stderr)
	}
}
