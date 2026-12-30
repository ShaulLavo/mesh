package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session/execution"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/worker"
)

// A journal that cannot be locked in time is busy, not a sign that the caller
// lost its job. Found by the native MCP streaming benchmark under load, where
// a job's own owner was told access.denied while tailing its output.
func TestBoundExecutionLockTimeoutIsNotADenial(t *testing.T) {
	f := newScopedFixture(t.Context(), t, false)
	sessions := filepath.Join(compactSocketTempDir(t), "s")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	l := f.server.lifecycle
	l.sessionsDir = sessions
	alice, aliceID := testCaller(t)
	bob, _ := testCaller(t)
	key := execution.Key{Host: string(l.host.ID), Class: execution.ApplicationClass, Principal: string(aliceID), Opaque: "term-1", Operation: execution.OperationExec}
	id := reserveTerminalJob(t, l, key)
	instance := reservedInstance(t, sessions, id)
	local := context.WithValue(t.Context(), localClientKey{}, true)
	control := func(ctx context.Context, kind string, caller protocol.CallerCredential) protocol.Control {
		request := protocol.Control{Type: kind, RequestID: "busy-" + kind, SessionID: id, Instance: instance, Caller: caller}
		response, handled, err := l.HandleControl(ctx, request)
		if !handled {
			t.Fatalf("%s not handled", kind)
		}
		if err != nil {
			return clientRequestError(request, err)
		}
		return response
	}

	release := holdJournalLock(t, filepath.Dir(sessions))
	for _, kind := range []string{protocol.TypeExecutionInspect, protocol.TypeExecutionKill} {
		busy, cancel := context.WithTimeout(local, 200*time.Millisecond)
		got := control(busy, kind, alice)
		cancel()
		if got.ErrorCode != stateUnavailableCode || got.ExecutionReceipt != nil || got.ExecutionPage != nil || got.ExecutionDelivery != "" {
			t.Fatalf("%s with a held journal lock = %+v", kind, got)
		}
	}
	release()

	if got := control(local, protocol.TypeExecutionInspect, bob); got.ErrorCode != accessDeniedCode {
		t.Fatalf("another caller after release = %+v", got)
	}
	got := control(local, protocol.TypeExecutionInspect, alice)
	if got.ErrorCode != "" || got.ExecutionReceipt == nil || got.ExecutionReceipt.KillRequested {
		t.Fatalf("owner after release = %+v (the busy kill must not have been recorded)", got)
	}
}

// busyJournalLifecycle is a lifecycle whose launches run launch. Its control
// sends one request from the daemon's own account and returns the reply a
// client gets.
func busyJournalLifecycle(t *testing.T, launch func(state string) error) (l *lifecycle, state string, control func(protocol.Control) protocol.Control) {
	t.Helper()
	state = compactSocketTempDir(t)
	host, _, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	l = mustLifecycle(t, lifecycleConfig{Catalog: &lifecycleTestCatalog{}, Connector: failingLifecycleConnector(),
		Host: storage.Host{ID: storage.HostID(host.ID), MeshIdentity: host.ID}, SessionsDir: filepath.Join(state, "s"),
		Launch: func(cfg worker.LaunchConfig) (worker.Launched, error) {
			return worker.Launched{Meta: worker.Meta{Reservation: cfg.Reservation}}, launch(state)
		}})
	t.Cleanup(l.closeExecution)
	local := context.WithValue(t.Context(), localClientKey{}, true)
	return l, state, func(request protocol.Control) protocol.Control {
		request.RequestID, request.RequestKey = "busy", "busy"
		reply, err := l.executionControl(local, request)
		if err != nil {
			return clientRequestError(request, err)
		}
		return reply
	}
}

func busyJournalJob(state string) protocol.Control {
	return protocol.Control{Type: protocol.TypeExecutionCreate, ExecutionKind: execution.KindPipe, Cwd: state, Command: []string{"/bin/true"}}
}

// A job that started keeps its receipt in the reply when the journal is too
// busy to record its publication. Without it the client is told only that a
// lock timed out, and does not learn which session runs its command.
func TestCreateNamesItsStartedJobWhenTheJournalIsBusy(t *testing.T) {
	_, state, control := busyJournalLifecycle(t, func(state string) error {
		holdJournalLock(t, state)
		return nil
	})
	got := control(busyJournalJob(state))
	if got.ErrorCode != stateUnavailableCode {
		t.Fatalf("create with a journal busy after the launch = %+v", got)
	}
	if r := got.ExecutionReceipt; r == nil || r.SessionID == "" || r.Phase != executionLivePhase || r.LaunchOutcome != "started" {
		t.Fatalf("receipt of a started job = %+v", r)
	}
}

// Only the daemon that tried the launch knows that nothing started. If it
// gives up on a busy journal, the key stays uncertain for ever.
func TestFailedLaunchIsRecordedOnceABusyJournalIsFree(t *testing.T) {
	_, state, control := busyJournalLifecycle(t, func(state string) error {
		// Longer than a request's own wait for the journal.
		time.AfterFunc(2*time.Second, holdJournalLock(t, state))
		return errors.New("no worker")
	})
	for _, request := range []protocol.Control{busyJournalJob(state), {Type: protocol.TypeExecutionRequest}} {
		got := control(request)
		r := got.ExecutionReceipt
		if r == nil || r.Phase != executionTerminalPhase || r.LaunchOutcome != "not_started" {
			t.Fatalf("%s after a failed launch = %+v, receipt %+v", request.Type, got, r)
		}
	}
}

// A job can finish between a lookup's first read and its question to the
// worker. When the journal is then too busy for the second read, the client is
// asked to try again: its result exists, so the outcome is not unknown.
func TestLookupOfABusyJournalIsNotAnUnknownOutcome(t *testing.T) {
	l, state, control := busyJournalLifecycle(t, func(string) error { return nil })
	j, err := l.executionJournal()
	if err != nil {
		t.Fatal(err)
	}
	job := busyJournalJob(state)
	intent, err := execution.Normalize(execution.Intent{Kind: job.ExecutionKind, Cwd: job.Cwd, Command: job.Command})
	if err != nil {
		t.Fatal(err)
	}
	key := execution.Key{Host: string(l.host.ID), Class: executionLocalAccountClass, Principal: "daemon-account", Opaque: "busy"}
	r, _, env, err := l.reserveExecution(t.Context(), j, key, intent)
	if err != nil {
		t.Fatal(err)
	}
	b := r.Binding
	attempt, err := execution.StartAttempt(t.Context(), state, b, intent, env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = attempt.Close() })
	dir := filepath.Join(l.sessionsDir, b.Reservation.ID)
	meta := worker.Meta{ID: b.Reservation.ID, Reservation: &b.Reservation, ExecutionKind: b.Mode(), State: worker.StateDetached, BootID: worker.BootID()}
	if err := errors.Join(worker.WriteMeta(dir, meta), os.Remove(paths.Launching(dir))); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", paths.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	released := make(chan func(), 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		code := 0
		if err := attempt.Finish(execution.Result{Binding: b, Termination: execution.Termination{Kind: "exit", Code: &code}, Capture: execution.CaptureNotRecorded}); err != nil {
			t.Error(err)
		}
		released <- holdJournalLock(t, state)
		_ = conn.Close()
	}()

	request := protocol.Control{Type: protocol.TypeExecutionRequest}
	if got := control(request); got.ErrorCode != stateUnavailableCode {
		t.Fatalf("lookup of a finished job with a busy journal = %+v", got)
	}
	(<-released)()
	if got := control(request); got.ErrorCode != "" || got.ExecutionReceipt == nil || got.ExecutionReceipt.Phase != executionTerminalPhase {
		t.Fatalf("lookup once the journal is free = %+v", got)
	}
}

func reservedInstance(t *testing.T, sessions, id string) string {
	t.Helper()
	// #nosec G304 -- The test's own temporary sessions directory.
	raw, err := os.ReadFile(filepath.Join(sessions, id, ".reservation"))
	if err != nil {
		t.Fatal(err)
	}
	var reservation struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal(raw, &reservation); err != nil || reservation.Instance == "" {
		t.Fatalf("reservation %s: %q %v", id, raw, err)
	}
	return reservation.Instance
}

// holdJournalLock takes the execution journal's lock the way another daemon
// operation would, so every journal read waits on it.
func holdJournalLock(t *testing.T, state string) func() {
	t.Helper()
	// #nosec G304 -- The test's own temporary state directory.
	file, err := os.OpenFile(filepath.Join(state, "execution", "journal.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
	}
	t.Cleanup(release)
	return release
}
