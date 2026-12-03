package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/testenv"
	"github.com/shaul/mesh/internal/worker"
)

// goneCommandSessions reports the command gone before any exit is recorded.
// A worker that answers records the exit on the next look, the way a worker
// still writing its exit record does; one that does not answer never does.
type goneCommandSessions struct {
	*fakeDemandSessions
	answers bool
	code    int
}

func (f *goneCommandSessions) sessionProcesses(_ context.Context, id string) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.answers {
		f.exits[id] = f.code
	}
	return nil, fmt.Errorf("session %s: %w", id, worker.ErrCommandGone)
}

func (f *goneCommandSessions) exitRecordable(string) bool { return f.answers }

func goneCommandManager(t *testing.T, answers bool) (*demandManager, *goneCommandSessions) {
	fake := &goneCommandSessions{fakeDemandSessions: newFakeDemandSessions(), answers: answers, code: 7}
	mgr := newDemandManager(t.Context(), fake, nil)
	mgr.poll = time.Millisecond
	mgr.verifyListeners = func(_ context.Context, processes func() ([]int, error), _ []uint16) (map[uint16]sockdiag.AttributedListener, error) {
		_, err := processes()
		return nil, err
	}
	return mgr, fake
}

var goneCommandService = meshserve.Service{
	Name:   "app:7k3d",
	Kind:   meshserve.Proxy,
	Target: "18080",
	Demand: &meshserve.Demand{Command: "srv", ReadyTimeout: time.Hour},
}

// A command that exits before its listener is attributed is reported with
// the exit status its worker records, and its session is not stopped.
func TestDemandReadinessReportsTheExitOfACommandGoneBeforeAttribution(t *testing.T) {
	mgr, fake := goneCommandManager(t, true)
	err := mgr.awaitReady(t.Context(), goneCommandService, "S1")
	if err == nil || !strings.Contains(err.Error(), "the command exited with status 7") {
		t.Fatalf("awaitReady = %v, want the recorded exit status", err)
	}
	fake.mu.Lock()
	stopped := fake.stopped
	fake.mu.Unlock()
	if len(stopped) != 0 {
		t.Fatalf("stopped %v, want an exited session left alone", stopped)
	}
}

// A command gone with its worker fails readiness at once instead of waiting
// for an exit record nothing will write.
func TestDemandReadinessFailsACommandGoneWithItsWorker(t *testing.T) {
	mgr, _ := goneCommandManager(t, false)
	err := mgr.awaitReady(t.Context(), goneCommandService, "S1")
	if err == nil || !strings.Contains(err.Error(), "command exited before listener attribution") {
		t.Fatalf("awaitReady = %v, want the command reported gone", err)
	}
}

// The exit is recordable while the worker answers, and stays so once it has
// recorded the exit and closed its socket. Stale running metadata with no
// worker is not.
func TestExitRecordableFollowsTheWorkerAndItsRecord(t *testing.T) {
	sessions := testenv.SocketTempDir(t)
	life := &lifecycle{sessionsDir: sessions}
	dir := filepath.Join(sessions, "S1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(state string) {
		t.Helper()
		if err := worker.WriteMeta(dir, worker.Meta{ID: "S1", State: state, Command: []string{"srv"}, Cwd: "/"}); err != nil {
			t.Fatal(err)
		}
	}
	write(worker.StateRunning)
	if life.exitRecordable("S1") {
		t.Fatal("stale running metadata with no worker counts as recordable")
	}
	listener, err := net.Listen("unix", paths.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !life.exitRecordable("S1") {
		t.Fatal("an answering worker does not count as recordable")
	}
	_ = listener.Close()
	write(worker.StateExited)
	if !life.exitRecordable("S1") {
		t.Fatal("a recorded exit with the socket closed does not count as recordable")
	}
}
