package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/worker"
)

// endedLaunches publishes each replacement as a session that already exited.
type endedLaunches struct {
	worker.RecoveryRuntime
	launched  []string
	loseReply bool
}

func (r *endedLaunches) Launch(_ context.Context, launch recovery.Launch) error {
	r.launched = append(r.launched, launch.ID)
	dir, err := paths.SessionDir(launch.ID)
	if err != nil {
		return fmt.Errorf("locate replacement: %w", err)
	}
	meta := worker.Meta{Reservation: &launch.Reservation, ID: launch.ID, RecoveredFrom: launch.SourceID, State: worker.StateExited,
		Command: launch.Command, Cwd: launch.Cwd, CreatedAt: commandTestTime}
	if err := worker.WriteMeta(dir, meta); err != nil {
		return fmt.Errorf("publish replacement: %w", err)
	}
	if err := os.Remove(paths.Launching(dir)); err != nil {
		return fmt.Errorf("publish replacement: %w", err)
	}
	if r.loseReply {
		return errors.New("reply lost")
	}
	return nil
}

func TestSourceOfferedAfterForgettingItsReplacementCanBeRecovered(t *testing.T) {
	for _, loseReply := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost reply %t", loseReply), func(t *testing.T) { testOfferedSource(t, loseReply) })
	}
}

func testOfferedSource(t *testing.T, loseReply bool) {
	t.Helper()
	setupCommandTestHost(t)
	stateDir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	host, _, err := identity.LoadOrCreate(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := paths.SessionDir("7K3D")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	source := worker.Meta{Reservation: &session.Reservation{ID: "7K3D", Instance: "0123456789abcdef0123456789abcdef", Purpose: session.Generic},
		ID: "7K3D", State: worker.StateRunning, Command: []string{"bash"}, Cwd: t.TempDir(), CreatedAt: commandTestTime}
	if err := worker.WriteMeta(dir, source); err != nil {
		t.Fatal(err)
	}
	root, err := paths.SessionsDir()
	if err != nil {
		t.Fatal(err)
	}
	runtime := &endedLaunches{RecoveryRuntime: worker.RecoveryRuntime{SessionsDir: root, HostID: host.ID}, loseReply: loseReply}
	config := recovery.Config{SessionsDir: root, HostID: host.ID, BootID: worker.BootID(), Runtime: runtime}
	if _, err := recovery.Recover(t.Context(), config, recovery.Request{SessionID: "7K3D"}); errors.Is(err, recovery.ErrUncertain) != loseReply || err != nil && !loseReply {
		t.Fatal(err)
	}
	runtime.loseReply = false
	assertWindowOffers(t)

	first := runtime.launched[0]
	replacement, err := Find(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := forgetLocalSession(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	assertWindowOffers(t, "7K3D")
	next, err := recovery.Recover(t.Context(), config, recovery.Request{SessionID: "7K3D"})
	if err != nil || next.Existing || next.SessionID == first || len(runtime.launched) != 2 {
		t.Fatalf("recovery of the offered source = %+v %v, launched %v", next, err, runtime.launched)
	}
	assertWindowOffers(t)
}

func assertWindowOffers(t *testing.T, want ...string) {
	t.Helper()
	local, err := localSessionRows()
	if err != nil {
		t.Fatal(err)
	}
	var offered []string
	for _, row := range windowSessionRows(local) {
		offered = append(offered, row.ID)
	}
	if !slices.Equal(offered, want) {
		t.Fatalf("window offers %v, want %v", offered, want)
	}
}

// reservingLaunches runs a hook after a recovery reserved its session and
// before its source names it.
type reservingLaunches struct {
	*endedLaunches
	reserved func()
}

func (r *reservingLaunches) Reserve(ctx context.Context) (session.Reservation, error) {
	ref, err := r.endedLaunches.Reserve(ctx)
	if hook := r.reserved; hook != nil {
		r.reserved = nil
		hook()
	}
	return ref, err //nolint:wrapcheck // test double
}

func TestOfflineForgetWaitsForARecoveryOfTheSameSession(t *testing.T) {
	setupCommandTestHost(t)
	config, err := localRecoveryConfig()
	if err != nil {
		t.Fatal(err)
	}
	writeLocalSessionDir(t, "7K3D", worker.StateExited)
	runtime := &reservingLaunches{endedLaunches: &endedLaunches{RecoveryRuntime: worker.RecoveryRuntime{SessionsDir: config.SessionsDir, HostID: config.HostID}}}
	config.Runtime = runtime
	first, err := recovery.Recover(t.Context(), config, recovery.Request{SessionID: "7K3D"})
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := Find(first.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	runtime.reserved = func() {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		if err := forgetLocalSession(ctx, replacement); err == nil || !strings.Contains(err.Error(), "try again") {
			t.Errorf("forget during its recovery = %v", err)
		}
		if got, err := recovery.Recover(t.Context(), config, recovery.Request{SessionID: "7K3D"}); err != nil || got.SessionID != first.SessionID {
			t.Errorf("source during the recovery = %+v %v", got, err)
		}
	}
	if _, err := recovery.Recover(t.Context(), config, recovery.Request{SessionID: first.SessionID}); err != nil {
		t.Fatal(err)
	}
	if len(runtime.launched) != 2 {
		t.Fatalf("launched %v, want one replacement of each session", runtime.launched)
	}
	if err := forgetLocalSession(t.Context(), replacement); err != nil {
		t.Fatalf("forget after the recovery = %v", err)
	}
}
