package daemon

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/worker"
)

// goneCommandSessions reports the command gone before the worker has
// recorded its exit, the way a worker still writing the exit record does.
type goneCommandSessions struct {
	*fakeDemandSessions
	code int
}

func (f *goneCommandSessions) sessionProcesses(_ context.Context, id string) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exits[id] = f.code
	return nil, fmt.Errorf("session %s: %w", id, worker.ErrCommandGone)
}

// A command that exits before its listener is attributed is reported with
// the exit status the worker records, and its session is not stopped.
func TestDemandReadinessReportsTheExitOfACommandGoneBeforeAttribution(t *testing.T) {
	fake := &goneCommandSessions{fakeDemandSessions: newFakeDemandSessions(), code: 7}
	mgr := newDemandManager(t.Context(), fake, nil)
	mgr.poll = time.Millisecond
	mgr.verifyListeners = func(ctx context.Context, processes func() ([]int, error), _ []uint16) (map[uint16]sockdiag.AttributedListener, error) {
		_, err := processes()
		return nil, err
	}
	svc := meshserve.Service{
		Name:   "app:7k3d",
		Kind:   meshserve.Proxy,
		Target: "18080",
		Demand: &meshserve.Demand{Command: "srv", ReadyTimeout: time.Minute},
	}
	err := mgr.awaitReady(t.Context(), svc, "S1")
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
