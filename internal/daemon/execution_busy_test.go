package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync"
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

// The worker can finish after admission while another request holds the journal.
// A new wait still needs admission before it can learn anything about the job.
func TestWaitKeepsItsAdmittedReceiptWhenTheJournalIsBusy(t *testing.T) {
	l := executionCatalogLifecycle(t, &lifecycleTestCatalog{})
	ctx := localServerContext(t.Context())
	id := reserveTerminalJob(t, l, busyJournalKey(l))
	instance := reservedInstance(t, l.sessionsDir, id)
	req := protocol.Control{Type: protocol.TypeExecutionWait, RequestID: "wait", SessionID: id, Instance: instance, TimeoutMillis: 10000}
	job, _, err := l.admitBoundExecution(ctx, req)
	if err != nil || job.journal == nil {
		t.Fatalf("admit wait: %v", err)
	}
	finishTerminalCapture(t, l, id, instance, "done")
	release := holdJournalLock(t, filepath.Dir(l.sessionsDir))
	_, err = l.actOnBoundExecution(ctx, req, job)
	if err == nil {
		t.Fatal("wait completed with the journal locked")
	}
	got := clientRequestError(req, err)
	if got.ErrorCode != stateUnavailableCode || !reflect.DeepEqual(got.ExecutionReceipt, executionWireReceipt(job.receipt)) {
		t.Errorf("admitted wait: code %q, receipt %+v", got.ErrorCode, got.ExecutionReceipt)
	}

	busy, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	_, err = l.boundExecutionControl(busy, req)
	cancel()
	release()
	if err == nil {
		t.Fatal("admitted a new wait with the journal locked")
	}
	got = clientRequestError(req, err)
	if got.ErrorCode != stateUnavailableCode || got.ExecutionReceipt != nil {
		t.Fatalf("new wait: code %q, receipt %+v", got.ErrorCode, got.ExecutionReceipt)
	}
	retry, err := l.boundExecutionControl(ctx, req)
	r := retry.ExecutionReceipt
	if err != nil || retry.ExecutionWait != executionWaitCompleted || r == nil || r.Instance != instance || r.Result == nil {
		t.Fatalf("wait after release: %q, receipt %+v, error %v", retry.ExecutionWait, r, err)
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

// An equal create names the job its reservation read, also when the journal is
// too busy to look the job up again.
func TestRepeatedCreateNamesItsJobWhenTheJournalIsBusy(t *testing.T) {
	l, state, control := busyJournalLifecycle(t, func(string) error { return nil })
	job := busyJournalJob(state)
	created := control(job).ExecutionReceipt
	if created == nil {
		t.Fatal("create returned no receipt")
	}
	j, err := l.executionJournal()
	if err != nil {
		t.Fatal(err)
	}
	key, intent := busyJournalKey(l), normalizedIntent(t, job)
	_, err = l.createExecution(t.Context(), job, j, key, func() (execution.Receipt, bool, []string, execution.Intent, error) {
		r, owner, env, err := l.reserveExecution(t.Context(), j, key, intent)
		holdJournalLock(t, state)
		return r, owner, env, intent, err
	})
	got := clientRequestError(job, err)
	if r := got.ExecutionReceipt; got.ErrorCode != stateUnavailableCode || r == nil || r.Instance != created.Instance || r.Phase != executionLivePhase {
		t.Fatalf("repeated create with a busy journal = %+v, receipt %+v", got, r)
	}
}

func busyJournalKey(l *lifecycle) execution.Key {
	return execution.Key{Host: string(l.host.ID), Class: executionLocalAccountClass, Principal: "daemon-account", Opaque: "busy"}
}

func normalizedIntent(t *testing.T, job protocol.Control) execution.Intent {
	t.Helper()
	intent, err := execution.Normalize(execution.Intent{Kind: job.ExecutionKind, Cwd: job.Cwd, Command: job.Command, Cols: job.Cols, Rows: job.Rows, Term: job.Term})
	if err != nil {
		t.Fatal(err)
	}
	return intent
}

// A job can finish between a lookup's first read and its question to the
// worker. The lookup reads again and returns the result. With a journal too
// busy for that read the client is asked to try again, and only a job without
// a result has an unknown outcome.
func TestLookupOfAJobThatEndsBetweenItsReads(t *testing.T) {
	terminal := protocol.Control{ExecutionKind: execution.KindPTY, Cols: 80, Rows: 24, Term: "dumb"}
	pipe := protocol.Control{ExecutionKind: execution.KindPipe}
	for _, test := range []struct {
		name           string
		job            protocol.Control
		finished, busy bool
		code, phase    string
	}{
		{name: "pipe finished", job: pipe, finished: true, phase: executionTerminalPhase},
		{name: "pipe finished, journal busy", job: pipe, finished: true, busy: true, code: stateUnavailableCode, phase: "dispatched"},
		{name: "terminal finished", job: terminal, finished: true, phase: executionTerminalPhase},
		{name: "terminal finished, journal busy", job: terminal, finished: true, busy: true, code: stateUnavailableCode, phase: "dispatched"},
		{name: "terminal without a result", job: terminal, code: "request.outcome_unknown", phase: "uncertain"},
	} {
		t.Run(test.name, func(t *testing.T) {
			l, state, control := busyJournalLifecycle(t, func(string) error { return nil })
			test.job.Cwd, test.job.Command = state, []string{"/bin/true"}
			release := func() {}
			asked := endWhenAsked(t, l, state, test.job, func(publish func() error) error {
				if test.busy {
					var err error
					if release, err = lockJournal(state); err != nil {
						return err
					}
				}
				if !test.finished {
					return nil
				}
				return publish()
			})
			lookup := protocol.Control{Type: protocol.TypeExecutionRequest}
			got := control(lookup)
			if err := asked(); err != nil {
				t.Fatal(err)
			}
			release()
			if r := got.ExecutionReceipt; got.ErrorCode != test.code || r == nil || r.Phase != test.phase {
				t.Fatalf("lookup = %+v, receipt %+v", got, r)
			}
			if !test.busy {
				return
			}
			if got := control(lookup); got.ErrorCode != "" || got.ExecutionReceipt == nil || got.ExecutionReceipt.Phase != executionTerminalPhase {
				t.Fatalf("lookup once the journal is free = %+v", got)
			}
		})
	}
}

// endWhenAsked claims job and stands in for its worker, which ends as soon as
// the daemon asks it anything. end runs at that moment, and its publish makes
// the job's result appear. The result is synced beforehand, so a slow disk
// cannot delay that. asked returns once end has run, with its error.
func endWhenAsked(t *testing.T, l *lifecycle, state string, job protocol.Control, end func(publish func() error) error) (asked func() error) {
	t.Helper()
	j, err := l.executionJournal()
	if err != nil {
		t.Fatal(err)
	}
	intent := normalizedIntent(t, job)
	r, _, env, err := l.reserveExecution(t.Context(), j, busyJournalKey(l), intent)
	if err != nil {
		t.Fatal(err)
	}
	b := r.Binding
	attempt, err := execution.StartAttempt(t.Context(), state, b, intent, env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = attempt.Close() })
	code := 0
	result := filepath.Join(state, "execution", "attempts", b.Reservation.Instance, "result.json")
	dir := filepath.Join(l.sessionsDir, b.Reservation.ID)
	meta := worker.Meta{ID: b.Reservation.ID, Reservation: &b.Reservation, ExecutionKind: b.Mode(), State: worker.StateDetached, BootID: worker.BootID()}
	if err := errors.Join(
		attempt.Finish(execution.Result{Binding: b, Termination: execution.Termination{Kind: "exit", Code: &code}, Capture: execution.CaptureNotRecorded}),
		os.Rename(result, filepath.Join(state, "result.json")),
		worker.WriteMeta(dir, meta), os.Remove(paths.Launching(dir)),
	); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", paths.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			ended <- fmt.Errorf("the worker was never asked: %w", err)
			return
		}
		err = end(func() error { return os.Rename(filepath.Join(state, "result.json"), result) })
		ended <- errors.Join(err, conn.Close())
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return func() error {
		_ = listener.Close()
		return <-ended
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

// holdJournalLock holds the execution journal's lock until its release or the
// end of the test.
func holdJournalLock(t *testing.T, state string) func() {
	t.Helper()
	release, err := lockJournal(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return release
}

// lockJournal takes the execution journal's lock the way another daemon
// operation would, so every journal read waits on it.
func lockJournal(state string) (release func(), err error) {
	// #nosec G304 -- The test's own temporary state directory.
	file, err := os.OpenFile(filepath.Join(state, "execution", "journal.lock"), os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open the journal lock: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		return nil, errors.Join(fmt.Errorf("take the journal lock: %w", err), file.Close())
	}
	return sync.OnceFunc(func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
	}), nil
}
