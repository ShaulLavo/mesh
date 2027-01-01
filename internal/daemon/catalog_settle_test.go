package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/worker"
)

// lostReplies publishes each replacement as an exited session and then loses
// the launch reply, so the source's claim stays open.
type lostReplies struct {
	worker.RecoveryRuntime
	launched []string
	// reserved runs once, before the source names its next replacement.
	reserved func()
}

func (r *lostReplies) Reserve(ctx context.Context) (session.Reservation, error) {
	ref, err := r.RecoveryRuntime.Reserve(ctx)
	if hook := r.reserved; hook != nil {
		r.reserved = nil
		hook()
	}
	return ref, err //nolint:wrapcheck // test double
}

func (r *lostReplies) Launch(_ context.Context, launch recovery.Launch) error {
	r.launched = append(r.launched, launch.ID)
	dir, code := filepath.Join(r.SessionsDir, launch.ID), 0
	meta := worker.Meta{Reservation: &launch.Reservation, ID: launch.ID, RecoveredFrom: launch.SourceID, State: worker.StateExited, PID: 4242,
		Command: launch.Command, Cwd: launch.Cwd, CreatedAt: historyBase, ExitedAt: &historyBase, ExitCode: &code, BootID: "boot-a"}
	if err := worker.WriteMeta(dir, meta); err != nil {
		return fmt.Errorf("publish replacement: %w", err)
	}
	return errors.Join(os.Remove(paths.Launching(dir)), errors.New("reply lost"))
}

func TestCatalogSettlesTheClaimOfAForgottenReplacement(t *testing.T) {
	for name, forget := range map[string]func(t *testing.T, history historyCatalog, id string){
		"removed": func(t *testing.T, history historyCatalog, id string) {
			if err := history.catalog.Remove(t.Context(), storage.SessionID(id)); err != nil {
				t.Fatal(err)
			}
		},
		"marked while offline": func(t *testing.T, history historyCatalog, id string) {
			if err := os.WriteFile(paths.Forgotten(filepath.Join(history.root, id)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			history.reconcile(t)
		},
	} {
		t.Run(name, func(t *testing.T) { testSettledClaim(t, forget) })
	}
}

// lostReplacement recovers 7K3D into an exited session whose claim is open.
func lostReplacement(t *testing.T) (historyCatalog, *lostReplies, recovery.Config) {
	t.Helper()
	history := newHistoryCatalog(t, nil)
	history.seedMeta(t, worker.Meta{ID: "7K3D", PID: 4242, State: worker.StateExited, Command: []string{"bash"}, Cwd: history.root, CreatedAt: historyBase,
		ExitedAt: &historyBase, ExitCode: new(int), BootID: "boot-a",
		Reservation: &session.Reservation{ID: "7K3D", Instance: "0123456789abcdef0123456789abcdef", BootID: "boot-a", Purpose: session.Generic}})
	hostID := string(history.catalog.host.ID)
	runtime := &lostReplies{RecoveryRuntime: worker.RecoveryRuntime{SessionsDir: history.root, HostID: hostID}}
	config := recovery.Config{SessionsDir: history.root, HostID: hostID, Runtime: runtime}
	if _, err := recovery.Recover(t.Context(), config, recovery.Request{SessionID: "7K3D"}); !errors.Is(err, recovery.ErrUncertain) {
		t.Fatal(err)
	}
	history.reconcile(t)
	return history, runtime, config
}

func testSettledClaim(t *testing.T, forget func(t *testing.T, history historyCatalog, id string)) {
	t.Helper()
	history, runtime, config := lostReplacement(t)
	forget(t, history, runtime.launched[0])
	history.assertRemoved(t, runtime.launched[0])
	if _, err := recovery.Recover(t.Context(), config, recovery.Request{SessionID: "7K3D"}); !errors.Is(err, recovery.ErrUncertain) || len(runtime.launched) != 2 {
		t.Fatalf("recovery after forget = %v, launched %v", err, runtime.launched)
	}
}

// A removal that stops halfway leaves a directory that a recovery could still
// write to, so the two must not overlap.
func TestCatalogRemovalWaitsForARecoveryOfTheSameSession(t *testing.T) {
	history, runtime, config := lostReplacement(t)
	middle := runtime.launched[0]
	stuck := filepath.Join(history.root, middle, "stuck")
	if err := os.Mkdir(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o500); err != nil { //nolint:gosec // a directory that cannot be emptied
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) }) //nolint:gosec // lets the test directory be removed
	runtime.reserved = func() {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		if err := history.catalog.Remove(ctx, storage.SessionID(middle)); err == nil || !strings.Contains(err.Error(), "try again") {
			t.Errorf("removal during its recovery = %v", err)
		}
		_, _ = recovery.Recover(t.Context(), config, recovery.Request{SessionID: "7K3D"})
	}
	_, _ = recovery.Recover(t.Context(), config, recovery.Request{SessionID: middle})
	if len(runtime.launched) != 2 {
		t.Fatalf("launched %v, want one replacement of each session", runtime.launched)
	}
	history.assertKept(t, middle)
}

// A recovery lock left behind would keep the session from automatic cleanup.
func TestCatalogRefusedRemovalLeavesNoRecoveryLock(t *testing.T) {
	history := newHistoryCatalog(t, nil)
	history.running(t, "7K3D", "", "boot-a", historyBase)
	history.seed(t)
	if err := history.catalog.Remove(t.Context(), "7K3D"); err == nil {
		t.Fatal("removed a running session")
	}
	history.assertKept(t, "7K3D")
	history.assertNoClaimLeft(t, "7K3D")
}

// Forget can take and delete the lock file that automatic cleanup has just
// created. A lock on the deleted file would not keep recovery out.
func TestAutomaticRemovalClaimsOnlyTheCurrentLockFile(t *testing.T) {
	for _, recovering := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovery holds a new one %t", recovering), func(t *testing.T) { testReplacedLockFile(t, recovering) })
	}
}

func testReplacedLockFile(t *testing.T, recovering bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "recovery.lock")
	created, err := os.Create(path) //nolint:gosec // a file in the test directory
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if recovering {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, claimed, err := lockAutomaticClaim(created, path); claimed || err != nil {
		t.Fatalf("claim on a deleted lock file = %t, %v", claimed, err)
	}
	if _, err := os.Stat(path); recovering != (err == nil) {
		t.Fatalf("refused claim changed the lock file: %v", err)
	}
}
