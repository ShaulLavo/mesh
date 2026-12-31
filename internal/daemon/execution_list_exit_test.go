package daemon

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session/execution"
)

func TestExecutionListSeesCompletionDuringObservation(t *testing.T) {
	for _, kind := range []string{execution.KindPTY, execution.KindPipe} {
		t.Run(kind, func(t *testing.T) { checkListAtExit(t, kind) })
	}
}

func checkListAtExit(t *testing.T, kind string) {
	t.Helper()
	ctx := localServerContext(t.Context())
	l := executionCatalogLifecycle(t, &lifecycleTestCatalog{})
	j, err := l.executionJournal()
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Dir(l.sessionsDir)
	job := busyJournalJob(state)
	job.ExecutionKind = kind
	intent := normalizedIntent(t, job)
	r, owner, env, err := l.reserveExecution(ctx, j, busyJournalKey(l), intent)
	if err != nil || !owner {
		t.Fatalf("reserve: owner=%v err=%v", owner, err)
	}
	a, err := execution.StartAttempt(ctx, state, r.Binding, intent, env)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	if err := a.Published(); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Published(ctx, r.Binding); err != nil {
		t.Fatal(err)
	}
	req := protocol.Control{Type: protocol.TypeExecutionList, RequestID: "list", ExecutionListAll: true}
	before, err := l.executionListControl(ctx, req)
	if err != nil || len(before.ExecutionReceipts) != 1 || before.ExecutionReceipts[0].Phase != "uncertain" {
		t.Fatalf("without result: %+v, %v", before.ExecutionReceipts, err)
	}
	query, err := l.executionListQuery(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	// Publish after the list reads the receipt and before the worker check.
	query.Observe = func(ctx context.Context, current execution.Receipt, observation execution.ListObservation) (execution.Receipt, error) {
		term := execution.Termination{Kind: "exit", Code: new(7)}
		if err := a.Finish(execution.Result{Binding: r.Binding, Termination: term, Capture: execution.CaptureNotRecorded}); err != nil {
			t.Fatal(err)
		}
		return l.observeListedExecution(ctx, current, observation)
	}
	page, err := j.ListPage(ctx, query, nil)
	if err != nil || len(page.Receipts) != 1 {
		t.Fatalf("list: %+v, %v", page, err)
	}
	got := page.Receipts[0]
	if got.Binding != r.Binding || got.Phase != executionTerminalPhase || got.Result == nil || got.Result.Termination.Kind != "exit" || got.Result.Termination.Code == nil || *got.Result.Termination.Code != 7 {
		t.Fatalf("first list at exit: phase=%q result=%+v", got.Phase, got.Result)
	}
	saved, err := j.Peek(ctx, r.Binding)
	if err != nil || saved.Phase != executionTerminalPhase {
		t.Fatalf("saved phase=%q, err=%v", saved.Phase, err)
	}
}
