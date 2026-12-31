package execution

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// The worker initializes the PTY capture before starting the child. Only
// publication distinguishes a live terminal from this point in setup.
func dispatchedContextPTY(t *testing.T) (*Journal, Receipt, *Capture) {
	t.Helper()
	j := contextJournal(t)
	c := openTestContext(t, j, ownerA, "terminal", j.files.root.Name())
	key := jobKey(ownerA, c.ID, "shell")
	resolve := func(c Context) (Intent, map[string]string, error) {
		return Intent{Kind: KindPTY, Cwd: c.Cwd, Command: []string{"/bin/sh"}}, nil, nil
	}
	allocate := func(s LaunchSnapshot) (Binding, error) {
		return newTestBinding(t, j, key, s.Intent, []string{"TERM=dumb"})
	}
	r, _, owner, err := j.ReserveInContextAndDispatch(t.Context(), key, Digest(key.Opaque), resolve, allocate)
	if err != nil || !owner || r.Phase != phaseDispatched {
		t.Fatalf("dispatch: owner=%v phase=%s err=%v", owner, r.Phase, err)
	}
	store := newStreamStore(j.files, r.Binding, KindPTY)
	if err := initializeStreams([]*streamStore{store}); err != nil {
		t.Fatal(err)
	}
	return j, r, &Capture{store: store}
}

func TestRebootInterruptsPublishedPTY(t *testing.T) {
	j, r, capture := dispatchedContextPTY(t)
	ctx, b := t.Context(), r.Binding
	if _, err := capture.commit(captureBatch{data: []byte("hello"), observed: 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Published(ctx, b); err != nil {
		t.Fatal(err)
	}
	closed, err := j.CloseContext(ctx, ownerA, r.Key.Context, nil)
	if err != nil {
		t.Fatal(err)
	}
	live, err := j.Lookup(ctx, r.Key)
	if err != nil || live.Phase != phaseLive || live.LaunchOutcome != outcomeStarted || live.Publication != publicationPublished {
		t.Fatalf("same boot: %+v %v", live, err)
	}

	boot := reopenTestJournal(t, j)
	got, _, owner, err := boot.ReserveInContextAndDispatch(ctx, r.Key, r.IntentDigest, nil, nil)
	if err != nil || owner || got.Binding != b || got.Phase != phaseTerminal || got.Result == nil {
		t.Fatalf("first replay after reboot: owner=%v phase=%s outcome=%s err=%v", owner, got.Phase, got.LaunchOutcome, err)
	}
	if got.LaunchOutcome != outcomeStarted || got.Publication != publicationPublished || got.Result.Termination != (Termination{Kind: interrupted, Reason: "host_reboot"}) {
		t.Fatalf("lost the proven start: %+v", got)
	}
	if got.Result.Capture != "incomplete" || len(got.Result.Streams) != 1 || got.OutputRetainUntil == nil || got.RetainUntil == nil {
		t.Fatalf("interrupted capture or retention: %+v", got)
	}
	if !got.OutputRetainUntil.Equal(got.TerminalAt.Add(7*24*time.Hour)) || !got.RetainUntil.Equal(got.TerminalAt.Add(receiptFloor)) {
		t.Fatalf("retention from %v: output=%v receipt=%v", got.TerminalAt, got.OutputRetainUntil, got.RetainUntil)
	}
	out := &Output{files: boot.files, streams: make(map[streamKey]*streamStore)}
	page, err := out.Page(ctx, b, KindPTY, "", MaxPage)
	if err != nil || !page.StreamClosed || page.CloseReason != interrupted || page.EOF || string(page.Bytes) != "hello" || page.Generation != got.Result.Streams[0].Generation {
		t.Fatalf("interrupted prefix: %+v %v", page, err)
	}
	if err := boot.RetireExact(ctx, filepath.Join(j.files.root.Name(), "s"), b, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	boot.now = func() time.Time { return closed.ExpiresAt().Add(time.Hour) }
	if err := boot.MaintainContexts(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := boot.GetContext(ctx, ownerA, closed.ID); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("closed context still pinned: %v", err)
	}
	kept, err := boot.Lookup(ctx, r.Key)
	if err != nil || kept.Binding != b || kept.Removal != removalRemoved || !kept.OutputExpired || !reflect.DeepEqual(kept.Result, got.Result) {
		t.Fatalf("compact receipt: %+v %v", kept, err)
	}
}

func TestRebootKeepsEvidenceOfAnEarlierPTYPublication(t *testing.T) {
	j, r, _ := dispatchedContextPTY(t)
	published, err := j.Published(t.Context(), r.Binding)
	if err != nil {
		t.Fatal(err)
	}
	// A previous reboot observation could mark the outcome unknown while
	// leaving the exact worker's publication intact.
	published.Phase, published.LaunchOutcome = phaseUncertain, outcomeUnknown
	if _, err := j.save(published); err != nil {
		t.Fatal(err)
	}
	boot := reopenTestJournal(t, j)
	q := ListQuery{Host: r.Key.Host, Class: r.Key.Class, Principal: r.Key.Principal, Context: r.Key.Context, IncludeEnded: true}
	page, err := boot.ListPage(t.Context(), q, nil)
	if err != nil || len(page.Receipts) != 1 || page.Receipts[0].Result == nil || page.Receipts[0].Result.Termination.Kind != interrupted {
		t.Fatalf("lost publication on list: %+v %v", page, err)
	}
}

func TestRebootLeavesUnpublishedPTYUncertain(t *testing.T) {
	j, r, capture := dispatchedContextPTY(t)
	boot := reopenTestJournal(t, j)
	if err := boot.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, _, owner, err := boot.ReserveInContextAndDispatch(t.Context(), r.Key, r.IntentDigest, nil, nil)
	if !errors.Is(err, ErrUnknown) || owner || got.Binding != r.Binding || got.Phase != phaseUncertain || got.Result != nil || got.RetainUntil != nil {
		t.Fatalf("unproven dispatch: owner=%v receipt=%+v err=%v", owner, got, err)
	}
	if m, err := capture.store.load(); err != nil || m.Closed {
		t.Fatalf("unproven stream closed: %+v %v", m, err)
	}
}

func TestRebootKeepsPTYExitBeforeAndAfterReceiptSettlement(t *testing.T) {
	j, r, capture := dispatchedContextPTY(t)
	if _, err := j.Published(t.Context(), r.Binding); err != nil {
		t.Fatal(err)
	}
	stream, err := capture.commit(captureBatch{final: true, reason: captureEOF})
	if err != nil {
		t.Fatal(err)
	}
	a := Attempt{files: j.files, binding: r.Binding}
	want := Result{Binding: r.Binding, Termination: Termination{Kind: "exit", Code: new(int)}, Capture: "complete", Streams: []StreamResult{stream}}
	if err := a.Finish(want); err != nil {
		t.Fatal(err)
	}
	boot := reopenTestJournal(t, j)
	got, err := boot.Lookup(t.Context(), r.Key)
	if err != nil || !reflect.DeepEqual(got.Result, &want) {
		t.Fatalf("worker result: %+v %v", got, err)
	}
	// A confirmed terminal receipt stands even if the payload later disappears.
	if err := j.files.root.Remove(streamPath(r.Binding, KindPTY, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	again, err := boot.Exact(t.Context(), r.Binding)
	if err != nil || !reflect.DeepEqual(again.Result, got.Result) {
		t.Fatalf("confirmed exit: %+v %v", again, err)
	}
}

func TestRebootCannotReplaceUnreadablePTYResult(t *testing.T) {
	j, r, capture := dispatchedContextPTY(t)
	if _, err := j.Published(t.Context(), r.Binding); err != nil {
		t.Fatal(err)
	}
	if _, err := j.files.Publish(attempt(r.Binding, "result.json"), struct{}{}, true); err != nil {
		t.Fatal(err)
	}
	boot := reopenTestJournal(t, j)
	got, err := boot.Lookup(t.Context(), r.Key)
	if err == nil || errors.Is(err, ErrUnknown) || got.Phase != phaseLive || got.Result != nil {
		t.Fatalf("damaged result: %+v %v", got, err)
	}
	if m, err := capture.store.load(); err != nil || m.Closed {
		t.Fatalf("overwrote capture after result error: %+v %v", m, err)
	}
}
