package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/worker"
)

// reservationFixture runs routes on real session directories. Only the
// worker process itself is imitated.
type reservationFixture struct {
	*runtimeFixture
	lifecycle *lifecycle
	launches  atomic.Int32
	launchErr atomic.Pointer[error]
	onLaunch  func()
}

func newReservationFixture(t *testing.T) *reservationFixture {
	t.Helper()
	f := &reservationFixture{runtimeFixture: newRuntimeFixture(t)}
	f.lifecycle = labelledTestLifecycle(t, &lifecycleTestCatalog{}, f.launch)
	f.manager.Close()
	f.manager = f.open(t, f.store)
	return f
}

func (f *reservationFixture) launch(cfg worker.LaunchConfig) (worker.Launched, error) {
	dir := filepath.Join(cfg.SessionsDir, cfg.Reservation.ID)
	if f.onLaunch != nil {
		f.onLaunch()
	}
	if failure := f.launchErr.Load(); failure != nil {
		// A launch that starts nothing cleans up what it was given.
		return worker.Launched{}, errors.Join(&recovery.LaunchFailure{Err: *failure}, os.RemoveAll(dir))
	}
	f.launches.Add(1)
	meta := worker.Meta{ID: cfg.Reservation.ID, Reservation: cfg.Reservation, BootID: cfg.Reservation.BootID, State: worker.StateRunning, PID: 1 << 30, Label: cfg.Label}
	return worker.Launched{Meta: meta, Dir: dir}, errors.Join(os.Remove(paths.Launching(dir)), worker.WriteMeta(dir, meta))
}

func (f *reservationFixture) open(t *testing.T, store serviceRuntimeStore) *demandManager {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	m := newDemandManager(ctx, f.lifecycle, func(error) {})
	m.bind = func(uint16) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	m.dial = func(context.Context, string) error { return nil }
	m.verifyListeners = nil
	m.poll, m.cleanupRetry, m.adoptionRetry = time.Millisecond, 0, 0
	m.now = f.clock.read
	if err := m.restoreRuntime(store); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); m.Close(); m.goroutines.Wait() })
	return m
}

func (f *reservationFixture) supervise(t *testing.T) {
	t.Helper()
	for range 4 {
		f.manager.supervise()
		settleDemand(t, f.manager)
		f.clock.advance(keptRestartDelay(keptRestartSteps))
	}
}

func (f *reservationFixture) sessionDirectories(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(f.lifecycle.sessionsDir)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, entry := range entries {
		if isCanonicalSessionID(entry.Name()) {
			ids = append(ids, entry.Name())
		}
	}
	return ids
}

func otherService(t *testing.T) meshserve.Service {
	t.Helper()
	other := keptService()
	other.Name, other.Target, other.Listens = "other", "5174", []meshserve.Listen{{Public: 5174, Upstream: 15174}}
	other, err := meshserve.Normalize(other)
	if err != nil {
		t.Fatal(err)
	}
	return other
}

func unsavedStarts() map[string]*runtimeFaultStore {
	return map[string]*runtimeFaultStore{
		"not saved":               {failWrite: true, failRead: true},
		"saved without an answer": {committedError: true, failRead: true},
	}
}

// The reservation of a start that could not be saved must not stay in the way
// of the service itself, of the same service added again, or of another one.
func TestUnsavedStartLeavesNoReservationBehind(t *testing.T) {
	for name, fault := range unsavedStarts() {
		t.Run(name, func(t *testing.T) {
			f := newReservationFixture(t)
			fault.serviceRuntimeStore = f.store
			f.manager.persistence.store = fault
			f.manager.Sync([]meshserve.Service{f.service})
			settleDemand(t, f.manager)
			if f.launches.Load() != 0 {
				t.Fatal("launched before the start was saved")
			}
			fault.heal()
			f.manager.reconcileRuntime()
			f.manager.Sync(nil)
			settleDemand(t, f.manager)
			f.supervise(t)
			if launches := f.launches.Load(); launches != 0 {
				t.Fatalf("the removed service started %d times", launches)
			}
			if left := f.sessionDirectories(t); len(left) != 0 {
				t.Fatalf("session directories %v remain of a start that launched nothing", left)
			}
			f.manager.Sync([]meshserve.Service{f.service, otherService(t)})
			settleDemand(t, f.manager)
			f.supervise(t)
			for _, route := range []string{"dev", "other"} {
				if status := f.manager.Status(route); status.State != protocol.DemandRunning {
					t.Fatalf("%s = %+v, want running", route, status)
				}
			}
		})
	}
}

// A daemon that restarts before it could give the start back must still see
// that nothing was launched.
func TestUnsavedStartIsSettledByTheNextDaemon(t *testing.T) {
	for name, fault := range unsavedStarts() {
		t.Run(name, func(t *testing.T) {
			f := newReservationFixture(t)
			fault.serviceRuntimeStore = f.store
			f.manager.persistence.store = fault
			f.manager.Sync([]meshserve.Service{f.service})
			settleDemand(t, f.manager)
			f.requireStartsAfterRestart(t)
		})
	}
}

func (f *reservationFixture) requireStartsAfterRestart(t *testing.T) {
	t.Helper()
	f.manager.Close()
	f.manager = f.open(t, f.store)
	f.manager.Sync([]meshserve.Service{f.service})
	settleDemand(t, f.manager)
	f.supervise(t)
	if status := f.manager.Status("dev"); f.launches.Load() != 1 || status.State != protocol.DemandRunning {
		t.Fatalf("after a restart: %d launches, %+v; want one running session", f.launches.Load(), status)
	}
}

func TestFailedLaunchIsSettledByTheNextDaemon(t *testing.T) {
	f := newReservationFixture(t)
	fault := &runtimeFaultStore{serviceRuntimeStore: f.store}
	f.manager.persistence.store = fault
	failure := errors.New("fork: resource temporarily unavailable")
	f.launchErr.Store(&failure)
	f.onLaunch = func() {
		fault.mu.Lock()
		defer fault.mu.Unlock()
		fault.failWrite, fault.failRead = true, true
	}
	f.manager.Sync([]meshserve.Service{f.service})
	settleDemand(t, f.manager)
	f.launchErr.Store(nil)
	f.onLaunch = nil
	f.requireStartsAfterRestart(t)
}

// A daemon can die between reserving a session and launching it.
func TestReservationWithoutALaunchIsSettledByTheNextDaemon(t *testing.T) {
	f := newReservationFixture(t)
	f.savedStart(t)
	f.requireStartsAfterRestart(t)
}

// A daemon can also die while it gives a reservation back, after the last file
// and before the directory.
func TestHalfReleasedReservationIsSettledByTheNextDaemon(t *testing.T) {
	f := newReservationFixture(t)
	dir := f.savedStart(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	f.requireStartsAfterRestart(t)
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty session directory: %v, want it removed", err)
	}
}

// savedStart leaves what a daemon that died before launching leaves.
func (f *reservationFixture) savedStart(t *testing.T) string {
	t.Helper()
	ref, err := f.lifecycle.reserveLabelled(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	now := f.clock.read()
	definition := cloneRuntimeDefinition(f.service)
	record := storage.ServiceRuntime{Name: f.service.Name, Definition: &definition, Generation: runtimeToken(), Phase: storage.ServiceStarting, Version: 1,
		Attempt: &storage.ServiceAttempt{Reference: ref, Launched: cloneRuntimeDefinition(f.service), StartedAt: now, Deadline: now.Add(time.Minute)}}
	if err := f.store.CompareServiceRuntime(t.Context(), nil, &record); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(f.lifecycle.sessionsDir, ref.ID)
}

// Whatever shows that a launch began, or that a worker runs, keeps the route
// from starting a second copy.
func TestAmbiguousLaunchIsNotStartedTwice(t *testing.T) {
	for name, leave := range map[string]func(*testing.T, string){
		"worker log": func(t *testing.T, dir string) {
			if err := os.WriteFile(paths.Log(dir), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"socket": func(t *testing.T, dir string) { staleSocket(t, dir) },
		"worker in a removed directory": func(t *testing.T, dir string) {
			startLivingWorker(t, dir)
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		},
		"worker in an emptied directory": func(t *testing.T, dir string) {
			startLivingWorker(t, dir)
			if err := errors.Join(os.RemoveAll(dir), os.Mkdir(dir, 0o700)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReservationFixture(t)
			leave(t, f.savedStart(t))
			f.manager.Close()
			f.manager = f.open(t, f.store)
			f.manager.Sync([]meshserve.Service{f.service})
			settleDemand(t, f.manager)
			f.supervise(t)
			if f.launches.Load() != 0 {
				t.Fatal("started a second copy beside an ambiguous launch")
			}
		})
	}
}
