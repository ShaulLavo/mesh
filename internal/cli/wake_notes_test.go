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

// useDiscovery replaces the search for the wired card.
func useDiscovery(t *testing.T, failure error) {
	t.Helper()
	before := discoverWiredCard
	t.Cleanup(func() { discoverWiredCard = before })
	discoverWiredCard = func(context.Context) (wake.NIC, error) {
		return wake.NIC{MAC: "02:00:5e:10:00:01"}, failure
	}
}

// Only "there is no wired card in use" may pass as such. After any other failed
// search, "allow" must not go on to the permission.
func TestAFailedSearchIsNotAMissingCard(t *testing.T) {
	broken := errors.New("ip timed out")
	for _, test := range []struct {
		failure, want error
	}{
		{fmt.Errorf("discover wake route: %w", wake.ErrNoLAN), nil},
		{fmt.Errorf("%w: target uses Wi-Fi", wake.ErrUnsupportedNIC), nil},
		{broken, broken},
	} {
		useDiscovery(t, test.failure)
		state, wired, err := armWake(t.Context(), io.Discard, true)
		if !errors.Is(err, test.want) || wired || state.Armed {
			t.Errorf("search failed with %v: armWake = %+v, %t, %v; want %v", test.failure, state, wired, err, test.want)
		}
	}
}

func TestAFailedSearchIsReportedByDeny(t *testing.T) {
	if wake.LeftSettings() {
		t.Skip("this machine has wake settings, and deny would ask for root")
	}
	broken := errors.New("ip timed out")
	useDiscovery(t, broken)
	state, _, err := armWake(t.Context(), io.Discard, false)
	if !errors.Is(err, broken) || len(state.Notes) != 0 {
		t.Errorf("notes = %q, error = %v; want only the failed search", state.Notes, err)
	}
	useDiscovery(t, wake.ErrNoLAN)
	state, _, err = armWake(t.Context(), io.Discard, false)
	if err != nil || !slices.Contains(state.Notes, wake.NoCardNote) {
		t.Errorf("notes = %q, error = %v; want the note that there is no card", state.Notes, err)
	}
}

// The card is on by the time the daemon is asked, so a failure there must not
// read as if nothing had happened.
func TestWakeAllowTellsThatTheCardIsOnWithoutItsPermission(t *testing.T) {
	t.Setenv("MESH_STATE_DIR", compactSocketTempDir(t))
	_, stderr, err := executeCommand(t, Dependencies{
		ArmWake: func(context.Context, io.Writer, bool) (wake.ArmState, bool, error) {
			return wake.ArmState{Device: "lan0", Supported: true, Armed: true, Notes: []string{"Warning: waking on lan0 ends with the next restart."}}, true, nil
		},
	}, "wake", "allow")
	if err == nil {
		t.Fatal("allow succeeded without a daemon")
	}
	for _, want := range []string{"waking is on for lan0, but its permission is not confirmed", "mesh wake deny"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want %q", err, want)
		}
	}
	if !strings.Contains(stderr, "ends with the next restart") {
		t.Errorf("stderr = %q, want the note about the restart", stderr)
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
