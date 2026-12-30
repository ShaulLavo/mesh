package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"

	meshdaemon "github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/wake"
)

// "arm" once turned waking off first, which threw away the settings it was
// about to look at.
func TestPrivilegedWakeCommandOnlyConfiguresWhatItsNameSays(t *testing.T) {
	for _, arm := range []bool{true, false} {
		var calls []string
		spy := func(name string) func(context.Context, string) (wake.ArmState, error) {
			return func(_ context.Context, mac string) (wake.ArmState, error) {
				calls = append(calls, name+" "+mac)
				return wake.ArmState{Device: "lan0", Armed: arm, Notes: []string{"Note: Mesh left a file in place."}}, nil
			}
		}
		command := armWakeCommand(arm, nicControls{arm: spy("arm"), disarm: spy("disarm")})
		var stdout, stderr strings.Builder
		command.SetOut(&stdout)
		command.SetErr(&stderr)
		command.SetArgs([]string{"--mac", "c8:7f:54:56:f7:47"})
		if err := command.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if want := []string{command.Name() + " c8:7f:54:56:f7:47"}; !slices.Equal(calls, want) {
			t.Fatalf("calls = %q, want %q", calls, want)
		}
		if want := fmt.Sprintf("lan0 armed=%t\n", arm); stdout.String() != want || stderr.String() != "Note: Mesh left a file in place.\n" {
			t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	}
}

// What stays behind after "wake deny" is for the user to know as well. The
// permission is gone in any case.
func TestWakeDenyTellsWhatIsLeft(t *testing.T) {
	open := errors.New("waking is off now, but Mesh can't tell whether it stays off after a restart")
	for name, failure := range map[string]error{"note": nil, "failure": open} {
		t.Run(name, func(t *testing.T) { testWakeDenyTellsWhatIsLeft(t, failure) })
	}
}

func testWakeDenyTellsWhatIsLeft(t *testing.T, failure error) {
	t.Helper()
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
	stdout, stderr, err := executeCommand(t, Dependencies{
		ArmWake: func(context.Context, io.Writer, bool) (wake.ArmState, bool, error) {
			return wake.ArmState{Device: "lan0", Notes: []string{"Note: Mesh left a file in place."}}, true, failure
		},
	}, "wake", "deny")
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	// Waking can be off now, so the message must not say that it is on.
	if want := "wake permission is revoked, but this machine may still wake: waking is off now, but Mesh can't tell whether it stays off after a restart"; err != nil && err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "Note: Mesh left a file in place.\n") || !strings.Contains(stdout, "Wake permission disabled") {
		t.Fatalf("stdout=%q stderr=%q, want the note and the revoked permission", stdout, stderr)
	}
}
