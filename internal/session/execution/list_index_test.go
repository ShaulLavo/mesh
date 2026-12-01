package execution

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/session"
)

func TestListIndexSeeksBeforeOpeningAndLeavesJournalFree(t *testing.T) {
	root := t.TempDir()
	j, err := Open(root, "boot-1", "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	query, first := seedListReceipts(t, root, 9998)
	if err := j.PrepareList(ctx); err != nil {
		t.Fatal(err)
	}
	j.maxActive = 10000
	application := openTestContext(t, j, ownerA, "unrelated", "/tmp")
	pause, observed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(pause) })
	defer release()
	var opens []string
	j.list.beforeConfirm = func(hash string) {
		opens = append(opens, hash)
		if len(opens) == 1 {
			close(observed)
			<-pause
		}
	}
	type outcome struct {
		page ListPageResult
		err  error
	}
	paged := make(chan outcome, 1)
	go func() {
		page, err := j.ListPage(ctx, query, nil)
		paged <- outcome{page, err}
	}()
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal("list did not open its matching receipt")
	}

	key := Key{Host: query.Host, Class: "device", Principal: "unrelated", Opaque: "reserve"}
	intent := Intent{Kind: KindPipe, Command: []string{"/bin/true"}, Cwd: "/tmp", Stdin: StdinClosed}
	ref := session.Reservation{ID: "7K3B", Instance: "11111111111111111111111111111111", BootID: j.boot, Purpose: PurposeForKind(KindPipe)}
	reserve := func() (Binding, error) { return NewBinding(key, intent, ref, nil), nil }
	if _, elected, err := j.Reserve(ctx, key, intent, reserve); err != nil || !elected {
		t.Fatalf("unrelated reservation while list paused: elected=%v err=%v", elected, err)
	}
	if _, elected, err := j.Reserve(ctx, key, intent, reserve); !errors.Is(err, ErrProgress) || elected {
		t.Fatalf("unrelated replay while list paused: elected=%v err=%v", elected, err)
	}
	launch, err := j.ResolveRun(ctx, ownerA, application.ID, func(c Context) (Intent, map[string]string, error) {
		return intent, c.Env, nil
	})
	if err != nil || launch.Context.ID != application.ID {
		t.Fatalf("context resolution while list paused: launch=%+v err=%v", launch, err)
	}
	release()
	got := <-paged
	if got.err != nil || len(got.page.Receipts) != 1 || got.page.Receipts[0].Key != first || got.page.NextCursor == nil {
		t.Fatalf("list: %+v, %v", got.page, got.err)
	}
	next := first
	next.Opaque = "job-9996"
	if want := []string{first.Hash(), next.Hash()}; !reflect.DeepEqual(opens, want) {
		t.Fatalf("opened %d receipts (%v), want row and lookahead %v", len(opens), opens, want)
	}
}

func TestListIndexReceiptRevisionDuringConfirmation(t *testing.T) {
	j, key, intent, env := journalFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	r, elected, err := reserveTest(t, j, key, intent, env)
	if err != nil || !elected {
		t.Fatalf("reserve: elected=%v err=%v", elected, err)
	}
	if err := j.PrepareList(ctx); err != nil {
		t.Fatal(err)
	}
	var changed error
	replace := sync.OnceFunc(func() { changed = j.MarkKill(ctx, r.Binding) })
	j.list.beforeConfirm = func(string) { replace() }
	page, err := j.ListPage(ctx, ListQuery{Host: key.Host, Class: key.Class, Principal: key.Principal}, nil)
	if err != nil || changed != nil || len(page.Receipts) != 1 || !page.Receipts[0].KillRequested {
		t.Fatalf("list should confirm the replacement descriptor: %+v, list err=%v, replace err=%v", page, err, changed)
	}
}

func TestListIndexPublishesAndPurgesThroughInterruptedSync(t *testing.T) {
	j, key, intent, env := journalFixture(t)
	ctx := t.Context()
	r, _, err := reserveTest(t, j, key, intent, env)
	if err != nil {
		t.Fatal(err)
	}
	query := ListQuery{Host: key.Host, Class: key.Class, Principal: key.Principal, IncludeEnded: true}
	if err := j.PrepareList(ctx); err != nil {
		t.Fatal(err)
	}
	fail := errors.New("interrupted")
	r.KillRequested = true
	replace := func(step string) {
		t.Helper()
		j.files.fault = failAtListStep(step, fail)
		gate, err := j.lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = j.save(r)
		_ = gate.Close()
		j.files.fault = nil
		if !errors.Is(err, fail) {
			t.Fatalf("save %s: %v", step, err)
		}
	}
	replace("publish")
	checkListKill(t, j, query, false)
	replace("directory_sync")
	checkListKill(t, j, query, true)
	j.list.invalidate()
	checkListKill(t, j, query, true)
	reopened, err := Open(j.files.root.Name(), j.boot, j.owner)
	if err != nil {
		t.Fatal(err)
	}
	checkListKill(t, reopened, query, true)
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	j.files.fault = failAtListStep("directory_sync", fail)
	gate, err := j.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = j.purgeListReceipt(key.Hash())
	_ = gate.Close()
	j.files.fault = nil
	if !errors.Is(err, fail) {
		t.Fatalf("purge after unlink: %v", err)
	}
	j.list.beforeConfirm = func(hash string) { t.Errorf("purged receipt %s was indexed", hash) }
	page, err := j.ListPage(ctx, query, nil)
	if err != nil || len(page.Receipts) != 0 {
		t.Fatalf("list after purge: %+v, %v", page, err)
	}
}

func checkListKill(t *testing.T, j *Journal, q ListQuery, want bool) {
	t.Helper()
	page, err := j.ListPage(t.Context(), q, nil)
	if err != nil || len(page.Receipts) != 1 || page.Receipts[0].KillRequested != want {
		t.Fatalf("list wanted killRequested=%v: %+v, %v", want, page, err)
	}
}

func failAtListStep(step string, fail error) func(string) error {
	return func(operation string) error {
		if operation == step {
			return fail
		}
		return nil
	}
}

func TestListIndexBreaksTiesAndAcceptsOlderCursor(t *testing.T) {
	j, key, intent, env := journalFixture(t)
	at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	j.now = func() time.Time { return at }
	var keys []Key
	for i := range 3 {
		k := key
		k.Opaque += string(rune('a' + i))
		ref := session.Reservation{ID: "7K3A", Instance: "0000000000000000000000000000000" + string(rune('1'+i)), BootID: j.boot, Purpose: PurposeForKind(intent.Kind)}
		r, _, err := j.Reserve(t.Context(), k, intent, func() (Binding, error) { return NewBinding(k, intent, ref, env), nil })
		if err != nil || r.Key != k {
			t.Fatalf("reserve: %+v, %v", r, err)
		}
		keys = append(keys, k)
	}
	q := ListQuery{Host: key.Host, Class: key.Class, Principal: key.Principal, Limit: 1}
	for i, want := range keys {
		page, err := j.ListPage(t.Context(), q, nil)
		if err != nil || len(page.Receipts) != 1 || page.Receipts[0].Key != want || (page.NextCursor != nil) != (i < len(keys)-1) {
			t.Fatalf("page %d: %+v, %v", i, page, err)
		}
		if page.NextCursor != nil {
			q.Cursor = *page.NextCursor
		}
	}
	old, err := json.Marshal(listCursorPayload{Host: key.Host, Class: key.Class, Principal: key.Principal, AcceptedAt: at, SessionID: "7K3A"})
	if err != nil {
		t.Fatal(err)
	}
	q.Cursor = base64.RawURLEncoding.EncodeToString(old)
	page, err := j.ListPage(t.Context(), q, nil)
	if err != nil || len(page.Receipts) != 0 {
		t.Fatalf("legacy cursor did not skip the full time and session tie: %+v, %v", page, err)
	}
}

func TestListIndexBudgetsObservedReceipts(t *testing.T) {
	root := t.TempDir()
	j, err := Open(root, "boot-1", "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	q, _ := seedListReceipts(t, root, 2)
	q.Limit, q.MaxBytes = 2, 500
	q.Observe = func(_ context.Context, r Receipt, _ ListObservation) (Receipt, error) {
		r.Cwd = string(make([]byte, 300))
		return r, nil
	}
	page, err := j.ListPage(t.Context(), q, func(r Receipt) int { return len(r.Cwd) })
	if err != nil || len(page.Receipts) != 1 || page.NextCursor == nil || len(page.Receipts[0].Cwd) != 300 {
		t.Fatalf("list must measure the observed receipt: %+v, %v", page, err)
	}
}

func TestListIndexReconcilesWritesDuringRebuild(t *testing.T) {
	j, key, intent, env := journalFixture(t)
	save := func(suffix string) Receipt {
		t.Helper()
		k := key
		k.Opaque += suffix
		r, _, err := reserveTest(t, j, k, intent, env)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	ended, purged := save("-ended"), save("-purged")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	release, scanned := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	j.list.afterScan = sync.OnceFunc(func() {
		close(scanned)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	errs := make(chan error, 1)
	go func() { errs <- j.PrepareList(ctx) }()
	select {
	case <-scanned:
	case <-ctx.Done():
		t.Fatal("index rebuild did not decode the initial tree")
	}

	newest := save("-new")
	if _, err := j.NotStarted(ctx, ended.Binding, "fixture"); err != nil {
		t.Fatal(err)
	}
	fence, err := j.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(j.purgeListReceipt(purged.Key.Hash()), fence.Close())
	if err != nil {
		t.Fatal(err)
	}
	resume()
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	query := ListQuery{Host: key.Host, Class: key.Class, Principal: key.Principal}
	active, err := j.ListPage(ctx, query, nil)
	if err != nil || len(active.Receipts) != 1 || active.Receipts[0].Key != newest.Key {
		t.Fatalf("active page after concurrent rebuild: %+v, %v", active, err)
	}
	query.IncludeEnded = true
	all, err := j.ListPage(ctx, query, nil)
	if err != nil || len(all.Receipts) != 2 || all.Receipts[0].Key != newest.Key || all.Receipts[1].Key != ended.Key {
		t.Fatalf("all page after concurrent rebuild: %+v, %v", all, err)
	}
}

func TestListIndexRestartsInvalidatedBuildAndResumesInvalidatedPage(t *testing.T) {
	root := t.TempDir()
	j, err := Open(root, "boot-1", "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	q, first := seedListReceipts(t, root, 2)
	q.Limit = 2
	j.list.afterScan = sync.OnceFunc(j.list.invalidate)
	if err := j.PrepareList(t.Context()); err != nil {
		t.Fatalf("prepare amid invalidation: %v", err)
	}
	second := first
	second.Opaque = "job-0"
	invalidate := sync.OnceFunc(j.list.invalidate)
	j.list.beforeConfirm = func(hash string) {
		if hash == second.Hash() {
			invalidate()
		}
	}
	page, err := j.ListPage(t.Context(), q, nil)
	if err != nil || len(page.Receipts) != 2 || page.Receipts[0].Key != first || page.Receipts[1].Key != second || page.NextCursor != nil {
		t.Fatalf("page after invalidation: %+v, %v", page, err)
	}
}
