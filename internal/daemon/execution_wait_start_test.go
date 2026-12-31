package daemon

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session/execution"
)

// Admit the wait while the job is dispatched and no worker has claimed it.
func admitLaunchingWait(t *testing.T) (*lifecycle, protocol.Control, boundJob, execution.Intent, []string) {
	t.Helper()
	l := executionCatalogLifecycle(t, &lifecycleTestCatalog{})
	ctx := localServerContext(t.Context())
	j, err := l.executionJournal()
	if err != nil {
		t.Fatal(err)
	}
	intent := normalizedIntent(t, busyJournalJob(filepath.Dir(l.sessionsDir)))
	r, owner, env, err := l.reserveExecution(ctx, j, busyJournalKey(l), intent)
	if err != nil || !owner {
		t.Fatalf("reserve: owner=%v err=%v", owner, err)
	}
	ref := r.Binding.Reservation
	req := protocol.Control{Type: protocol.TypeExecutionWait, RequestID: "wait", SessionID: ref.ID, Instance: ref.Instance, TimeoutMillis: 5000}
	job, _, err := l.admitBoundExecution(ctx, req)
	if err != nil || job.journal == nil || job.receipt.Binding != r.Binding || job.receipt.Phase != "uncertain" {
		t.Fatalf("admit wait: %+v, %v", job.receipt, err)
	}
	return l, req, job, intent, env
}

func TestWaitObservesFailedStartAfterAdmission(t *testing.T) {
	t.Run("launcher", func(t *testing.T) {
		l, req, job, _, _ := admitLaunchingWait(t)
		settled, err := job.journal.NotStarted(t.Context(), job.receipt.Binding, "worker_start_failed")
		if err != nil {
			t.Fatal(err)
		}
		got := waitForFailedStart(t, l, req, job)
		if !reflect.DeepEqual(got, executionWireReceipt(settled)) {
			t.Fatalf("wait receipt %+v, saved %+v", got, settled)
		}
	})
	t.Run("worker", func(t *testing.T) {
		l, req, job, intent, env := admitLaunchingWait(t)
		b := job.receipt.Binding
		attempt, err := execution.StartAttempt(t.Context(), filepath.Dir(l.sessionsDir), b, intent, env)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = attempt.Close() }()
		term := execution.Termination{Kind: "not_started", Reason: "child_start_failed"}
		if err := attempt.Finish(execution.Result{Binding: b, Termination: term, Capture: execution.CaptureNotRecorded}); err != nil {
			t.Fatal(err)
		}
		if got := waitForFailedStart(t, l, req, job); got.Result.Termination.Reason != term.Reason {
			t.Fatalf("worker result: %+v", got.Result)
		}
	})
}

func waitForFailedStart(t *testing.T, l *lifecycle, req protocol.Control, job boundJob) *protocol.ExecutionReceipt {
	t.Helper()
	ctx := localServerContext(t.Context())
	got, err := l.actOnBoundExecution(ctx, req, job)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := l.boundExecutionControl(ctx, req)
	r := retry.ExecutionReceipt
	if err != nil || retry.ExecutionWait != executionWaitCompleted || r == nil || r.Instance != req.Instance || r.Result == nil || r.Result.Termination.Kind != "not_started" {
		t.Fatalf("retry: %q, receipt %+v, error %v", retry.ExecutionWait, r, err)
	}
	if got.ExecutionWait != executionWaitCompleted || !reflect.DeepEqual(got.ExecutionReceipt, r) {
		t.Fatalf("admitted wait: %q, receipt %+v; retry: %q, receipt %+v", got.ExecutionWait, got.ExecutionReceipt, retry.ExecutionWait, r)
	}
	return got.ExecutionReceipt
}

func TestWaitWithoutStartEvidenceKeepsUncertainReceipt(t *testing.T) {
	l, req, job, intent, _ := admitLaunchingWait(t)
	// Failure of another launch must not make this wait depend on a busy journal.
	key := busyJournalKey(l)
	key.Opaque = "unrelated"
	other, owner, _, err := l.reserveExecution(t.Context(), job.journal, key, intent)
	if err != nil || !owner {
		t.Fatalf("second reserve: owner=%v err=%v", owner, err)
	}
	if _, err := job.journal.NotStarted(t.Context(), other.Binding, "worker_start_failed"); err != nil {
		t.Fatal(err)
	}
	holdJournalLock(t, filepath.Dir(l.sessionsDir))
	req.TimeoutMillis = 50
	got, err := l.actOnBoundExecution(localServerContext(t.Context()), req, job)
	if err != nil || got.ExecutionWait != executionWaitTimedOut || !reflect.DeepEqual(got.ExecutionReceipt, executionWireReceipt(job.receipt)) {
		t.Fatalf("wait: %q, receipt %+v, error %v", got.ExecutionWait, got.ExecutionReceipt, err)
	}
}
