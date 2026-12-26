package daemon

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/worker"
)

// Leave a refused socket and running metadata, as when the worker and its
// command are killed together before the worker can publish an exit.
func TestRuntimeInterruptedCommand(t *testing.T) {
	for _, scenario := range []string{"cleanup", "supervise", "missing-directory", "stop-during-launch"} {
		t.Run(scenario, func(t *testing.T) { checkInterruptedCommand(t, scenario) })
	}
}

func checkInterruptedCommand(t *testing.T, scenario string) {
	f := newRuntimeFixture(t)
	f.service.Demand.KeepRunning = false
	f.service.Demand.Idle = time.Hour
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	lc := labelledTestLifecycle(t, &lifecycleTestCatalog{}, func(cfg worker.LaunchConfig) (worker.Launched, error) {
		dir := filepath.Join(cfg.SessionsDir, cfg.Reservation.ID)
		meta := worker.Meta{ID: cfg.Reservation.ID, Reservation: cfg.Reservation, BootID: cfg.Reservation.BootID,
			State: worker.StateRunning, PID: cmd.Process.Pid, ProcessBirth: worker.CaptureProcessBirth(cmd.Process.Pid)}
		if err := worker.WriteMeta(dir, meta); err != nil {
			return worker.Launched{}, fmt.Errorf("publish fixture: %w", err)
		}
		if scenario == "stop-during-launch" {
			_, _, err := f.manager.route("dev").acceptStop()
			return worker.Launched{Meta: meta}, err
		}
		return worker.Launched{Meta: meta}, nil
	})
	f.manager.persistence.sessions = lc
	f.sync(t)
	if scenario == "stop-during-launch" {
		if release, err := f.manager.Enter(t.Context(), "dev"); err == nil {
			release()
			t.Fatal("superseded launch became ready")
		}
		settleDemand(t, f.manager)
	} else {
		enterRuntime(t, f.manager)
	}
	first := f.record(t).Attempt.Reference
	dir := filepath.Join(lc.sessionsDir, first.ID)
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: paths.Socket(dir), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	_ = stale.Close()
	if scenario == "missing-directory" || scenario == "stop-during-launch" {
		f.manager.Close()
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		f.manager = f.open(t, f.store)
		f.manager.persistence.sessions = lc
		f.sync(t)
	}
	if scenario == "cleanup" && f.manager.Stop(t.Context(), "dev") == nil {
		t.Fatal("refused socket certified a live command stopped")
	}
	f.manager.supervise()
	settleDemand(t, f.manager)
	if got := f.record(t).Attempt; got == nil || got.Reference != first {
		t.Fatal("released a live command")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	f.manager.supervise()
	settleDemand(t, f.manager)
	if f.record(t).Attempt != nil || f.manager.Status("dev").State != protocol.DemandStopped {
		t.Fatalf("dead command still owned: %+v", f.manager.Status("dev"))
	}
	f.manager.persistence.sessions = f.sessions
	enterRuntime(t, f.manager)
	if starts, _ := f.sessions.counts(); starts != 1 || f.record(t).Attempt.Reference == first {
		t.Fatal("next request did not start exactly one new session")
	}
}

func enterRuntime(t *testing.T, manager *demandManager) {
	t.Helper()
	release, err := manager.Enter(t.Context(), "dev")
	if err != nil {
		t.Fatal(err)
	}
	release()
	settleDemand(t, manager)
}

// An idle timer can admit a stop while the supervisor is saving the exit.
// The stop must join that outcome even if there is no longer an attempt.
func TestRuntimeIdleDuringTerminalWrite(t *testing.T) {
	f := newRuntimeFixture(t)
	f.service.Demand.KeepRunning = false
	f.service.Demand.Idle = time.Hour
	f.sync(t)
	enterRuntime(t, f.manager)
	route := f.manager.route("dev")
	route.mu.Lock()
	token := route.idleToken
	route.mu.Unlock()
	gate := newDemandBarrier(t)
	f.manager.persistence.store = &runtimeFaultStore{serviceRuntimeStore: f.store, gate: gate}
	f.sessions.crashAt(f.record(t).Attempt.Reference.ID, f.clock.read())
	done := make(chan struct{})
	go func() {
		route.checkSession()
		close(done)
	}()
	awaitDemandSignal(t, gate.entered, "supervisor saving exit")
	route.idleExpired(token)
	gate.unblock()
	awaitDemandSignal(t, done, "terminal write")
	settleDemand(t, f.manager)
	if f.record(t).Attempt != nil || f.manager.Status("dev").State != protocol.DemandStopped {
		t.Fatalf("idle stop lost terminal result: %+v", f.manager.Status("dev"))
	}
	enterRuntime(t, f.manager)
}

func TestRuntimeReusedPIDWaitsForWorker(t *testing.T) {
	lc := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	ref, err := lc.reserveLabelled(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(lc.sessionsDir, ref.ID)
	// Use a PID that is live but does not lead a process group.
	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	birth := worker.CaptureProcessBirth(cmd.Process.Pid)
	if birth == nil {
		t.Fatal("missing fixture birth time")
	}
	meta := worker.Meta{ID: ref.ID, Reservation: &ref, BootID: ref.BootID, State: worker.StateDetached, PID: cmd.Process.Pid, ProcessBirth: birth}
	if birth.Ticks != 0 {
		birth.Ticks++
	} else {
		birth.Sec++
	}
	if err := worker.WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	attempt := &storage.ServiceAttempt{Reference: ref}
	listener, err := net.Listen("unix", paths.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	got := lc.ownedFate(t.Context(), attempt)
	_ = listener.Close()
	if got.fate != sessionLive {
		t.Fatalf("released worker still draining output: %+v", got)
	}
	if got = lc.ownedFate(t.Context(), attempt); got.fate != sessionEnded || !got.interrupted {
		t.Fatalf("recycled PID kept the attempt alive: %+v", got)
	}
}
