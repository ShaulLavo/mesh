package execution

import (
	"reflect"
	"testing"
)

// The worker may already have reaped its child when the kill reaches it.
// Its final result can arrive after the durable intent, even on a new daemon.
func TestKillIntentPreservesWorkerTermination(t *testing.T) {
	for _, term := range []Termination{
		{Kind: "exit", Code: new(int)},
		{Kind: "signal", Signal: new(15)},
		{Kind: "killed", Code: new(7)},
		{Kind: "killed", Signal: new(1)},
	} {
		t.Run(term.Kind, func(t *testing.T) { checkKillResult(t, term) })
	}
}

func checkKillResult(t *testing.T, term Termination) {
	t.Helper()
	j, key, intent, env := pipeJournalFixture(t)
	b, a := claimedAttempt(t, j, key, intent, env)
	ctx := t.Context()
	if _, err := j.Published(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := j.MarkKill(ctx, b); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(j.files.root.Name(), j.boot, "replacement")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if got, err := reopened.Peek(ctx, b); err != nil || !got.KillRequested || got.Result != nil {
		t.Fatalf("kill intent: %+v, %v", got, err)
	}
	want := Result{Binding: b, Termination: term, Capture: CaptureNotRecorded}
	if err := a.Finish(want); err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Lookup(ctx, key)
	if err != nil || !got.KillRequested || got.Phase != phaseTerminal || !reflect.DeepEqual(got.Result, &want) {
		t.Fatalf("after kill request: result %+v, want %+v, err=%v", got.Result, want, err)
	}
	replay, owner, err := reserveTest(t, j, key, intent, env)
	if err != nil || owner || replay.Binding != b || !replay.KillRequested || !reflect.DeepEqual(replay.Result, &want) {
		t.Fatalf("key replay: owner=%v receipt=%+v err=%v", owner, replay, err)
	}
}
