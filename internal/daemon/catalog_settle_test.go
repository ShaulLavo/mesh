package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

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

func testSettledClaim(t *testing.T, forget func(t *testing.T, history historyCatalog, id string)) {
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
	forget(t, history, runtime.launched[0])
	history.assertRemoved(t, runtime.launched[0])
	if _, err := recovery.Recover(t.Context(), config, recovery.Request{SessionID: "7K3D"}); !errors.Is(err, recovery.ErrUncertain) || len(runtime.launched) != 2 {
		t.Fatalf("recovery after forget = %v, launched %v", err, runtime.launched)
	}
}
