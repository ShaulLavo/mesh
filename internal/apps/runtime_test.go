package apps

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/webauth"
)

type fakeManagedWorkers struct {
	mu           sync.Mutex
	servers      map[string]*httptest.Server
	identities   map[string]uint64
	nextIdentity uint64
	stopCalls    []string
	startCalls   []string
	failStart    func(label string, spec ServerSpec) error
	failStop     func(label string) error
	setupHook    func(label, command, cwd string) (string, error)
}

func newFakeManagedWorkers() *fakeManagedWorkers {
	return &fakeManagedWorkers{
		servers:    make(map[string]*httptest.Server),
		identities: make(map[string]uint64),
	}
}

func (w *fakeManagedWorkers) StartServer(_ context.Context, label string, spec ServerSpec) (ServerRunning, error) {
	w.mu.Lock()
	w.startCalls = append(w.startCalls, label+":"+spec.Command)
	failStart := w.failStart
	w.mu.Unlock()
	if failStart != nil {
		if err := failStart(label, spec); err != nil {
			return ServerRunning{}, err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if old := w.servers[label]; old != nil {
		old.Close()
	}
	body := spec.Command + "@" + filepath.Base(spec.Cwd)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Add("Set-Cookie", "__Host-mesh-owner=forged")
		rw.Header().Add("Set-Cookie", "app_session=ok")
		if r.URL.Path == "/slow" {
			<-r.Context().Done()
			return
		}
		rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(rw, body+":"+r.URL.RawQuery) //nolint:gosec // text/plain test fixture echoing query string
	}))
	w.nextIdentity++
	w.servers[label] = srv
	w.identities[label] = w.nextIdentity
	addr := netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "http://"))
	return ServerRunning{
		SessionID: "sess-" + label,
		Upstream:  sockdiag.AttributedListener{Address: addr, Identity: w.nextIdentity},
	}, nil
}

func (w *fakeManagedWorkers) StopServer(_ context.Context, label string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopCalls = append(w.stopCalls, label)
	if w.failStop != nil {
		if err := w.failStop(label); err != nil {
			return err
		}
	}
	if old := w.servers[label]; old != nil {
		old.Close()
		delete(w.servers, label)
		delete(w.identities, label)
	}
	return nil
}

func (w *fakeManagedWorkers) VerifyServer(_ context.Context, label string, _ int) (sockdiag.AttributedListener, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	srv := w.servers[label]
	if srv == nil {
		return sockdiag.AttributedListener{}, errors.New("server stopped")
	}
	addr := netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "http://"))
	return sockdiag.AttributedListener{Address: addr, Identity: w.identities[label]}, nil
}

func (w *fakeManagedWorkers) ReconcileServers(ctx context.Context, active map[string]ServerSpec) error {
	w.mu.Lock()
	var stale []string
	for key := range w.servers {
		if _, keep := active[key]; !keep {
			stale = append(stale, key)
		}
	}
	var missing []string
	for key := range active {
		if w.servers[key] == nil {
			missing = append(missing, key)
		}
	}
	w.mu.Unlock()
	for _, key := range stale {
		if err := w.StopServer(ctx, key); err != nil {
			return err
		}
	}
	for _, key := range missing {
		if _, err := w.StartServer(ctx, key, active[key]); err != nil {
			return err
		}
	}
	return nil
}

func (w *fakeManagedWorkers) RunSetup(_ context.Context, label, command, cwd string, _ []string) (string, error) {
	if w.setupHook != nil {
		return w.setupHook(label, command, cwd)
	}
	return "ok", nil
}

func (w *fakeManagedWorkers) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for label, srv := range w.servers {
		srv.Close()
		delete(w.servers, label)
	}
}

type unifiedFixture struct {
	store    *storage.Store
	key      ed25519.PrivateKey
	dataRoot string
	workers  *fakeManagedWorkers
	clock    *atomic.Int64
	holder   *Holder
	cfg      HolderConfig
}

func newUnifiedFixture(t *testing.T) *unifiedFixture {
	t.Helper()

	store, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "mesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clock := &atomic.Int64{}
	clock.Store(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixNano())
	workers := newFakeManagedWorkers()
	t.Cleanup(workers.Close)

	f := &unifiedFixture{
		store:    store,
		key:      key,
		dataRoot: filepath.Join(t.TempDir(), "apps-data"),
		workers:  workers,
		clock:    clock,
	}
	f.cfg = HolderConfig{
		Store:         store,
		Key:           key,
		DataRoot:      f.dataRoot,
		Workers:       workers,
		ViewHostReady: func(string) bool { return true },
		ClientIP:      func(*http.Request) netip.Addr { return netip.MustParseAddr("100.64.0.10") },
		Now:           f.now,
	}
	f.holder, err = NewHolder(context.Background(), f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if f.holder != nil {
			f.holder.Close()
		}
	})
	return f
}

func (f *unifiedFixture) now() time.Time {
	return time.Unix(0, f.clock.Load()).UTC()
}

func (f *unifiedFixture) advance(d time.Duration) {
	f.clock.Add(int64(d))
}

func (f *unifiedFixture) restart(t *testing.T) {
	t.Helper()
	if f.holder != nil {
		f.holder.Close()
	}
	var err error
	f.holder, err = NewHolder(context.Background(), f.cfg)
	if err != nil {
		t.Fatal(err)
	}
}

func (f *unifiedFixture) uploadFiles(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	src := t.TempDir()
	for name, body := range files {
		full := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	digest, err := Pack(context.Background(), src, &buf, 0)
	if err != nil {
		t.Fatal(err)
	}
	begun, err := f.holder.Handle(context.Background(), Request{Action: "upload.begin"})
	if err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	for offset := 0; offset < len(data); offset += ChunkSize {
		end := min(len(data), offset+ChunkSize)
		if _, err := f.holder.Handle(context.Background(), Request{
			Action:   "upload.chunk",
			UploadID: begun.UploadID,
			Offset:   int64(offset),
			Data:     data[offset:end],
		}); err != nil {
			t.Fatal(err)
		}
	}
	return begun.UploadID, digest
}

func (f *unifiedFixture) createStatic(t *testing.T, files map[string]string) Record {
	t.Helper()
	uploadID, digest := f.uploadFiles(t, files)
	token, err := RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.holder.Handle(context.Background(), Request{
		Action:       "create",
		Kind:         kindStatic,
		UploadID:     uploadID,
		Digest:       digest,
		RequestToken: token,
	})
	if err != nil {
		t.Fatal(err)
	}
	return *res.App
}

func (f *unifiedFixture) pairBrowser(t *testing.T) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, ManagementOrigin()+"/pair", strings.NewReader("return=%2F"))
	req.Header.Set("Origin", ManagementOrigin())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := httptest.NewRecorder()
	f.holder.ServeHost(resp, req, ManagementHost())
	if resp.Code != http.StatusOK {
		t.Fatalf("start pairing status = %d: %s", resp.Code, resp.Body.String())
	}
	var pairCookie *http.Cookie
	for _, c := range resp.Result().Cookies() {
		if c.Name == webauth.PairCookie {
			pairCookie = c
		}
	}
	if pairCookie == nil {
		t.Fatal("missing pair cookie")
	}
	rt := f.holder.RuntimeForTest()
	pairReq := httptest.NewRequest(http.MethodGet, ManagementOrigin()+"/", nil)
	pairReq.AddCookie(pairCookie)
	pending, err := rt.auth.Pending(context.Background(), pairReq)
	if err != nil {
		t.Fatal(err)
	}
	token, err := RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:       "browser.approve",
		Code:         pending.Code,
		RequestToken: token,
	}); err != nil {
		t.Fatal(err)
	}
	statusReq := httptest.NewRequest(http.MethodGet, ManagementOrigin()+"/pair/status", nil)
	statusReq.AddCookie(pairCookie)
	statusResp := httptest.NewRecorder()
	f.holder.ServeHost(statusResp, statusReq, ManagementHost())
	if statusResp.Code != http.StatusOK {
		t.Fatalf("promote status = %d: %s", statusResp.Code, statusResp.Body.String())
	}
	for _, c := range statusResp.Result().Cookies() {
		if c.Name == webauth.OwnerCookie {
			return c
		}
	}
	t.Fatal("missing owner cookie")
	return nil
}

func (f *unifiedFixture) viewCookieFor(t *testing.T, ownerCookie *http.Cookie, appID string) *http.Cookie {
	t.Helper()
	rt := f.holder.RuntimeForTest()
	nonceRec := httptest.NewRecorder()
	nonceHash, err := rt.auth.BeginView(nonceRec)
	if err != nil {
		t.Fatal(err)
	}
	var nonceCookie *http.Cookie
	for _, c := range nonceRec.Result().Cookies() {
		if c.Name == webauth.ViewNonceCookie {
			nonceCookie = c
		}
	}
	viewReq := httptest.NewRequest(http.MethodGet, ManagementOrigin()+"/view?id="+appID+"&view_nonce="+nonceHash, nil)
	viewReq.AddCookie(ownerCookie)
	viewRec := httptest.NewRecorder()
	f.holder.ServeHost(viewRec, viewReq, ManagementHost())
	if viewRec.Code != http.StatusSeeOther {
		t.Fatalf("view issue status = %d: %s", viewRec.Code, viewRec.Body.String())
	}
	loc := viewRec.Header().Get("Location")
	consumeReq := httptest.NewRequest(http.MethodGet, loc, nil)
	consumeReq.AddCookie(nonceCookie)
	consumeRec := httptest.NewRecorder()
	f.holder.ServeHost(consumeRec, consumeReq, appID+"."+Domain())
	if consumeRec.Code != http.StatusSeeOther {
		t.Fatalf("view consume status = %d: %s", consumeRec.Code, consumeRec.Body.String())
	}
	for _, c := range consumeRec.Result().Cookies() {
		if c.Name == webauth.ViewCookie {
			return c
		}
	}
	t.Fatal("missing view cookie")
	return nil
}

func TestUnifiedLifecycleIdempotencyAndUploadRetry(t *testing.T) {
	f := newUnifiedFixture(t)
	uploadID, digest := f.uploadFiles(t, map[string]string{"index.html": "<h1>hello</h1>"})
	token1, _ := RandomToken()
	createReq := Request{
		Action:       "create",
		Kind:         kindStatic,
		UploadID:     uploadID,
		Digest:       digest,
		RequestToken: token1,
	}
	first, err := f.holder.Handle(context.Background(), createReq)
	if err != nil {
		t.Fatal(err)
	}
	// Replay with identical token returns exact same app without allocating another.
	replay, err := f.holder.Handle(context.Background(), createReq)
	if err != nil || replay.App == nil || replay.App.ID != first.App.ID {
		t.Fatalf("replay got %+v, %v", replay, err)
	}
	// Reusing same token with different payload conflicts.
	conflictReq := createReq
	conflictReq.Kind = kindServer
	conflictReq.Command = "./srv"
	conflictReq.Port = 8080
	if _, err := f.holder.Handle(context.Background(), conflictReq); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("token conflict got %v, want ErrRequestConflict", err)
	}

	// Execute another owner operation (renew) overwriting app_registry_owner_receipts.
	token2, _ := RandomToken()
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:             "renew",
		ID:                 first.App.ID,
		ExpectedGeneration: 99,
		RequestToken:       token2,
	}); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("wrong expectedGeneration got %v, want ErrRequestConflict", err)
	}
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:             "renew",
		ID:                 first.App.ID,
		ExpectedGeneration: 1,
		RequestToken:       token2,
	}); err != nil {
		t.Fatal(err)
	}

	// Retry original upload with a NEW token after another owner op still resolves
	// to the same app instead of allocating a duplicate!
	token3, _ := RandomToken()
	retryReq := createReq
	retryReq.RequestToken = token3
	resolved, err := f.holder.Handle(context.Background(), retryReq)
	if err != nil || resolved.App == nil || resolved.App.ID != first.App.ID {
		t.Fatalf("upload retry after another op got %+v, %v; want %s", resolved, err, first.App.ID)
	}

	// Expired upload cannot allocate a new app.
	expUploadID, expDigest := f.uploadFiles(t, map[string]string{"index.html": "late"})
	f.advance(uploadTTL + time.Minute)
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:   "create",
		Kind:     kindStatic,
		UploadID: expUploadID,
		Digest:   expDigest,
	}); err == nil {
		t.Fatal("expired upload unexpectedly allocated an app")
	}
}

func TestOldDomainOverlapAndRetirementIndependentOfCurrentPolicy(t *testing.T) {
	f := newUnifiedFixture(t)

	app := f.createStatic(t, map[string]string{"index.html": "overlap"})
	// Also record a historical hostname from a domain no longer present in today's policy.
	historicalHost := app.ID + ".retired.example"
	if err := f.store.WithAppWriteTx(context.Background(), storage.AppWriteOptions{}, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(context.Background(),
			"INSERT INTO app_registry_hostnames (hostname, owner_id, app_label, active) VALUES (?, ?, ?, 1)",
			historicalHost, f.holder.OwnerID(), app.ID,
		); err != nil {
			return fmt.Errorf("insert historical hostname: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hosts, err := f.store.ListAppHostnames(context.Background(), app.ID)
	if err != nil || len(hosts) < 3 {
		t.Fatalf("hosts = %+v, err=%v", hosts, err)
	}

	if _, err := f.holder.Handle(context.Background(), Request{Action: "delete", ID: app.ID}); err != nil {
		t.Fatal(err)
	}
	after, err := f.store.ListAppHostnames(context.Background(), app.ID)
	if err != nil || len(after) != len(hosts) {
		t.Fatalf("after hosts = %+v, err=%v", after, err)
	}
	for _, h := range after {
		if h.Active {
			t.Fatalf("hostname %s stayed active after delete", h.Hostname)
		}
	}
	labelRow, ok, err := f.store.GetAppLabel(context.Background(), app.ID)
	if err != nil || !ok || labelRow.FinalStatus != statusDeleted {
		t.Fatalf("labelRow = %+v ok=%v err=%v", labelRow, ok, err)
	}
	live, err := f.store.CountLiveApps(context.Background())
	if err != nil || live != 0 {
		t.Fatalf("live apps = %d, err=%v", live, err)
	}
}

func TestServerSharedPortUpdateAndWithdrawalCancelsActiveStream(t *testing.T) {
	f := newUnifiedFixture(t)
	ownerCookie := f.pairBrowser(t)

	u1, d1 := f.uploadFiles(t, map[string]string{"app.txt": "v1"})
	res1, err := f.holder.Handle(context.Background(), Request{
		Action:   "create",
		Kind:     kindServer,
		Command:  "srv-v1",
		Port:     18080,
		UploadID: u1,
		Digest:   d1,
	})
	if err != nil {
		t.Fatal(err)
	}
	app := *res1.App
	vc := f.viewCookieFor(t, ownerCookie, app.ID)

	// Serve v1 and verify reserved Mesh auth cookies are stripped while app cookies pass through.
	req := httptest.NewRequest(http.MethodGet, URL(app.ID)+"/?q=1", nil)
	req.AddCookie(vc)
	rec := httptest.NewRecorder()
	f.holder.ServeHost(rec, req, app.ID+"."+Domain())
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "srv-v1@") || rec.Header().Get("Set-Cookie") != "app_session=ok" {
		t.Fatalf("v1 response: code=%d body=%q set-cookie=%q", rec.Code, rec.Body.String(), rec.Header().Values("Set-Cookie"))
	}

	// Shared-port update failure settles old attempt, fails candidate, and rolls back to old workspace!
	uFail, dFail := f.uploadFiles(t, map[string]string{"app.txt": "broken"})
	f.workers.mu.Lock()
	f.workers.failStart = func(_ string, spec ServerSpec) error {
		if spec.Command == "srv-broken" {
			return errors.New("candidate failed to bind")
		}
		return nil
	}
	f.workers.mu.Unlock()
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:   "update",
		ID:       app.ID,
		Kind:     kindServer,
		Command:  "srv-broken",
		Port:     18080,
		UploadID: uFail,
		Digest:   dFail,
	}); err == nil {
		t.Fatal("broken candidate update unexpectedly succeeded")
	}
	f.workers.mu.Lock()
	f.workers.failStart = nil
	f.workers.mu.Unlock()

	// Verify old revision is still live after rollback.
	recAfterRollback := httptest.NewRecorder()
	f.holder.ServeHost(recAfterRollback, req, app.ID+"."+Domain())
	if recAfterRollback.Code != http.StatusOK || !strings.Contains(recAfterRollback.Body.String(), "srv-v1@") {
		t.Fatalf("rollback response: code=%d body=%q", recAfterRollback.Code, recAfterRollback.Body.String())
	}

	// Start a slow streaming request and verify delete cancels it immediately!
	slowDone := make(chan int, 1)
	go func() {
		slowReq := httptest.NewRequest(http.MethodGet, URL(app.ID)+"/slow", nil)
		slowReq.AddCookie(vc)
		slowRec := httptest.NewRecorder()
		f.holder.ServeHost(slowRec, slowReq, app.ID+"."+Domain())
		slowDone <- slowRec.Code
	}()
	// Wait until the slow request is registered on the app entry.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		entry := f.holder.RuntimeForTest().entryFor(app.ID)
		entry.activeMu.Lock()
		n := len(entry.cancels)
		entry.activeMu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if _, err := f.holder.Handle(context.Background(), Request{Action: "delete", ID: app.ID}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-slowDone:
	case <-time.After(3 * time.Second):
		t.Fatal("delete did not cancel active request stream")
	}
}

func TestBrowserAuthAmbiguousRevokeFencesQueuedWriterAndReloads(t *testing.T) {
	reloadEntered := make(chan struct{})
	releaseReload := make(chan struct{})
	var hooked atomic.Bool

	f := newUnifiedFixture(t)
	f.cfg.TestReloadHook = func(attempt int) {
		if attempt == 1 && hooked.CompareAndSwap(false, true) {
			close(reloadEntered)
			<-releaseReload
		}
	}
	f.restart(t)

	app := f.createStatic(t, map[string]string{"index.html": "<h1>secret</h1>"})
	ownerCookie := f.pairBrowser(t)

	// Find paired browser ID.
	listRes, err := f.holder.Handle(context.Background(), Request{Action: "browser.list"})
	if err != nil {
		t.Fatal(err)
	}
	var browsers []webauth.BrowserInfo
	if err := decodeJSON(listRes.Browsers, &browsers); err != nil || len(browsers) != 1 {
		t.Fatalf("browsers = %+v err=%v", browsers, err)
	}
	browserID := browsers[0].ID

	// Inject an ambiguous commit on browser.revoke: commit succeeds in SQLite,
	// then hook pauses briefly while a queued HTTP auth writer tries to write,
	// then returns a simulated post-commit error!
	inCommit := make(chan struct{})
	finishCommit := make(chan struct{})
	var injected atomic.Bool
	f.store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
		if injected.CompareAndSwap(false, true) {
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("commit revoke: %w", err)
			}
			close(inCommit)
			<-finishCommit
			return errors.New("simulated ambiguous post-commit io error")
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit tx: %w", err)
		}
		return nil
	})
	defer f.store.SetAppCommitHookForTest(nil)

	genBefore := f.holder.Generation()
	revokeToken, _ := RandomToken()
	revokeErrCh := make(chan error, 1)
	go func() {
		_, err := f.holder.Handle(context.Background(), Request{
			Action:       "browser.revoke",
			BrowserID:    browserID,
			RequestToken: revokeToken,
		})
		revokeErrCh <- err
	}()

	<-inCommit
	// Queue a concurrent HTTP browser-auth write (IssueView -> SaveAppStateWithWriter)
	// that blocks on store.appWriterMu behind the ambiguous revoke!
	queuedErrCh := make(chan error, 1)
	go func() {
		rt := f.holder.RuntimeForTest()
		nonceRec := httptest.NewRecorder()
		nonceHash, err := rt.auth.BeginView(nonceRec)
		if err != nil {
			queuedErrCh <- err
			return
		}
		viewReq := httptest.NewRequest(http.MethodGet, ManagementOrigin()+"/view?id="+app.ID, nil)
		viewReq.AddCookie(ownerCookie)
		_, err = rt.auth.IssueView(context.Background(), viewReq, f.holder.OwnerID(), app.ID, nonceHash)
		queuedErrCh <- err
	}()
	// Give queued writer time to block on store.appWriterMu / auth.mu.
	time.Sleep(25 * time.Millisecond)
	close(finishCommit)

	if err := <-revokeErrCh; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ambiguous revoke returned %v, want ErrUnavailable", err)
	}
	if err := <-queuedErrCh; err == nil {
		t.Fatal("queued HTTP auth write succeeded after ambiguous revoke")
	}

	// Wait until recovery loop enters reload and pauses on TestReloadHook.
	select {
	case <-reloadEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("recovery loop did not start reload")
	}

	// While unready:
	// 1. Recognized private hosts stay recognized and return 503.
	if !f.holder.HasHost(ManagementHost()) || !f.holder.HasHost(app.ID+"."+Domain()) {
		t.Fatal("recognized private hosts lost recognition while reloading")
	}
	rec503 := httptest.NewRecorder()
	if !f.holder.ServeHost(rec503, httptest.NewRequest(http.MethodGet, URL(app.ID)+"/", nil), app.ID+"."+Domain()) {
		t.Fatal("recognized app host returned handled=false while reloading")
	}
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("status while reloading = %d, want 503", rec503.Code)
	}
	// 2. Unknown domains return HasHost == false (404 at listener).
	if f.holder.HasHost("unknown.other.invalid") {
		t.Fatal("unknown domain matched HasHost")
	}
	// 3. Owner controls return transient ErrUnavailable.
	if _, err := f.holder.Handle(context.Background(), Request{Action: "list"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("owner control while reloading = %v, want ErrUnavailable", err)
	}

	// Release reload and verify recovery publishes fresh paired (Runtime, webauth.Service).
	close(releaseReload)
	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := f.holder.WaitReloaded(waitCtx, genBefore); err != nil {
		t.Fatalf("wait reload: %v", err)
	}

	// The committed revoke MUST be preserved (queued HTTP writer did NOT overwrite it!).
	afterList, err := f.holder.Handle(context.Background(), Request{Action: "browser.list"})
	if err != nil {
		t.Fatal(err)
	}
	var afterBrowsers []webauth.BrowserInfo
	if err := decodeJSON(afterList.Browsers, &afterBrowsers); err != nil || len(afterBrowsers) != 0 {
		t.Fatalf("browsers after reload = %+v (err=%v), want 0 (committed revoke must hold)", afterBrowsers, err)
	}

	// Replaying the same revoke token succeeds idempotently from the committed receipt!
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:       "browser.revoke",
		BrowserID:    browserID,
		RequestToken: revokeToken,
	}); err != nil {
		t.Fatalf("idempotent replay after ambiguous revoke reload failed: %v", err)
	}
}

func TestBrowserAuthAmbiguousApproveReloadsAndReplaysReceipt(t *testing.T) {
	f := newUnifiedFixture(t)

	// Start a browser pairing request.
	req := httptest.NewRequest(http.MethodPost, ManagementOrigin()+"/pair", strings.NewReader("return=%2F"))
	req.Header.Set("Origin", ManagementOrigin())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := httptest.NewRecorder()
	f.holder.ServeHost(resp, req, ManagementHost())
	if resp.Code != http.StatusOK {
		t.Fatalf("start pairing status = %d", resp.Code)
	}
	var pairCookie *http.Cookie
	for _, c := range resp.Result().Cookies() {
		if c.Name == webauth.PairCookie {
			pairCookie = c
		}
	}
	if pairCookie == nil {
		t.Fatal("missing pair cookie")
	}
	pairReq := httptest.NewRequest(http.MethodGet, ManagementOrigin()+"/", nil)
	pairReq.AddCookie(pairCookie)
	pending, err := f.holder.RuntimeForTest().auth.Pending(context.Background(), pairReq)
	if err != nil {
		t.Fatal(err)
	}

	var injected atomic.Bool
	f.store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
		if injected.CompareAndSwap(false, true) {
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("commit approve: %w", err)
			}
			return errors.New("simulated ambiguous approve commit")
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit tx: %w", err)
		}
		return nil
	})
	defer f.store.SetAppCommitHookForTest(nil)

	genBefore := f.holder.Generation()
	approveToken, _ := RandomToken()
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:       "browser.approve",
		Code:         pending.Code,
		RequestToken: approveToken,
	}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ambiguous approve returned %v, want ErrUnavailable", err)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := f.holder.WaitReloaded(waitCtx, genBefore); err != nil {
		t.Fatalf("wait reload: %v", err)
	}
	// Replay approve token returns idempotently from the committed receipt.
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:       "browser.approve",
		Code:         pending.Code,
		RequestToken: approveToken,
	}); err != nil {
		t.Fatalf("replay approve after reload failed: %v", err)
	}
	// Browser can now promote to an owner session on the reloaded auth service!
	statusReq := httptest.NewRequest(http.MethodGet, ManagementOrigin()+"/pair/status", nil)
	statusReq.AddCookie(pairCookie)
	statusRec := httptest.NewRecorder()
	f.holder.ServeHost(statusRec, statusReq, ManagementHost())
	if statusRec.Code != http.StatusOK {
		t.Fatalf("promote after ambiguous approve reload status = %d: %s", statusRec.Code, statusRec.Body.String())
	}
}

func decodeJSON(raw []byte, dst any) error {
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("decode json: %w", err)
	}
	return nil
}

func TestAmbiguousCreateCommitPreservesWorkspaceAndReplays(t *testing.T) {
	f := newUnifiedFixture(t)
	ownerCookie := f.pairBrowser(t)

	uploadID, digest := f.uploadFiles(t, map[string]string{"index.html": "<h1>committed-create</h1>"})
	token, _ := RandomToken()

	var injected atomic.Bool
	f.store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
		if injected.CompareAndSwap(false, true) {
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("commit create: %w", err)
			}
			return errors.New("simulated ambiguous create commit")
		}
		return tx.Commit()
	})
	defer f.store.SetAppCommitHookForTest(nil)

	genBefore := f.holder.Generation()
	createReq := Request{
		Action:       "create",
		Kind:         kindStatic,
		UploadID:     uploadID,
		Digest:       digest,
		RequestToken: token,
	}
	if _, err := f.holder.Handle(context.Background(), createReq); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ambiguous create returned %v, want ErrUnavailable", err)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := f.holder.WaitReloaded(waitCtx, genBefore); err != nil {
		t.Fatalf("wait reload after ambiguous create: %v", err)
	}

	replayed, err := f.holder.Handle(context.Background(), createReq)
	if err != nil {
		t.Fatalf("exact create retry failed: %v", err)
	}
	if replayed.App == nil || !replayed.App.Ready {
		t.Fatalf("replayed create app = %+v, want ready=true", replayed.App)
	}
	if replayed.Runtime == nil || replayed.Runtime.Root == "" {
		t.Fatalf("replayed create runtime = %+v", replayed.Runtime)
	}
	raw, err := os.ReadFile(filepath.Join(replayed.Runtime.Root, "index.html"))
	if err != nil || string(raw) != "<h1>committed-create</h1>" {
		t.Fatalf("committed index.html = %q, err=%v", string(raw), err)
	}

	vc := f.viewCookieFor(t, ownerCookie, replayed.App.ID)
	req := httptest.NewRequest(http.MethodGet, URL(replayed.App.ID)+"/", nil)
	req.AddCookie(vc)
	rec := httptest.NewRecorder()
	f.holder.ServeHost(rec, req, replayed.App.ID+"."+Domain())
	if rec.Code != http.StatusOK || rec.Body.String() != "<h1>committed-create</h1>" {
		t.Fatalf("served after reload: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestAmbiguousUpdateCommitPreservesWinningRevisionAndPrunesLoser(t *testing.T) {
	f := newUnifiedFixture(t)
	ownerCookie := f.pairBrowser(t)

	u1, d1 := f.uploadFiles(t, map[string]string{"index.html": "v1-data"})
	created, err := f.holder.Handle(context.Background(), Request{
		Action:   "create",
		Kind:     kindServer,
		Command:  "srv-v1",
		Port:     18101,
		UploadID: u1,
		Digest:   d1,
	})
	if err != nil {
		t.Fatal(err)
	}
	appID := created.App.ID
	oldRoot := created.Runtime.Root
	oldRev := created.App.Revision

	u2, d2 := f.uploadFiles(t, map[string]string{"index.html": "v2-data"})
	updateToken, _ := RandomToken()

	var injected atomic.Bool
	f.store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
		if injected.CompareAndSwap(false, true) {
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("commit update: %w", err)
			}
			return errors.New("simulated ambiguous update commit")
		}
		return tx.Commit()
	})
	defer f.store.SetAppCommitHookForTest(nil)

	genBefore := f.holder.Generation()
	updateReq := Request{
		Action:       "update",
		ID:           appID,
		Kind:         kindServer,
		Command:      "srv-v2",
		Port:         18102,
		UploadID:     u2,
		Digest:       d2,
		RequestToken: updateToken,
	}
	if _, err := f.holder.Handle(context.Background(), updateReq); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ambiguous update returned %v, want ErrUnavailable", err)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := f.holder.WaitReloaded(waitCtx, genBefore); err != nil {
		t.Fatalf("wait reload after ambiguous update: %v", err)
	}

	inspected, err := f.holder.Handle(context.Background(), Request{Action: "inspect", ID: appID})
	if err != nil {
		t.Fatalf("inspect after reload: %v", err)
	}
	if inspected.App == nil || !inspected.App.Ready || inspected.App.Revision == oldRev || inspected.Runtime.Port != 18102 {
		t.Fatalf("inspected after reload = %+v / %+v", inspected.App, inspected.Runtime)
	}
	raw, err := os.ReadFile(filepath.Join(inspected.Runtime.Root, "index.html"))
	if err != nil || string(raw) != "v2-data" {
		t.Fatalf("winning workspace index.html = %q, err=%v", string(raw), err)
	}
	if _, err := os.Stat(oldRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("losing old workspace %s was not pruned: %v", oldRoot, err)
	}

	// Winning worker must still be running and serving traffic; losing worker must be stopped.
	f.workers.mu.Lock()
	_, oldAlive := f.workers.servers[appID+":"+oldRev]
	_, newAlive := f.workers.servers[appID+":"+inspected.App.Revision]
	f.workers.mu.Unlock()
	if oldAlive {
		t.Fatal("losing revision worker was not stopped during reload reconciliation")
	}
	if !newAlive {
		t.Fatal("winning revision worker was stopped during ambiguous update")
	}

	vc := f.viewCookieFor(t, ownerCookie, appID)
	req := httptest.NewRequest(http.MethodGet, URL(appID)+"/?check=ok", nil)
	req.AddCookie(vc)
	rec := httptest.NewRecorder()
	f.holder.ServeHost(rec, req, appID+"."+Domain())
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "srv-v2@") {
		t.Fatalf("serve winning revision after reload: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestAmbiguousSweepAndBrowserMutationReloadHolder(t *testing.T) {
	t.Run("sweep expiry withdrawal", func(t *testing.T) {
		f := newUnifiedFixture(t)
		f.createStatic(t, map[string]string{"index.html": "expire-me"})
		f.advance(IdleTTL + time.Minute)

		var injected atomic.Bool
		f.store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
			if injected.CompareAndSwap(false, true) {
				if err := tx.Commit(); err != nil {
					return fmt.Errorf("commit sweep expiry: %w", err)
				}
				return errors.New("simulated ambiguous sweep commit")
			}
			return tx.Commit()
		})
		defer f.store.SetAppCommitHookForTest(nil)

		genBefore := f.holder.Generation()
		if err := f.holder.Sweep(context.Background()); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("ambiguous sweep returned %v, want ErrUnavailable", err)
		}

		waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := f.holder.WaitReloaded(waitCtx, genBefore); err != nil {
			t.Fatalf("holder did not reload after ambiguous sweep: %v", err)
		}

		// Subsequent owner list and HTTP requests must succeed (not stuck in ErrUnavailable).
		if _, err := f.holder.Handle(context.Background(), Request{Action: "list"}); err != nil {
			t.Fatalf("list after sweep reload failed: %v", err)
		}
		rec := httptest.NewRecorder()
		f.holder.ServeHost(rec, httptest.NewRequest(http.MethodGet, ManagementOrigin()+"/", nil), ManagementHost())
		if rec.Code == http.StatusServiceUnavailable {
			t.Fatalf("management host stuck in 503 after sweep reload")
		}
	})

	t.Run("browser HTTP mutation", func(t *testing.T) {
		f := newUnifiedFixture(t)
		app := f.createStatic(t, map[string]string{"index.html": "renew-me"})
		ownerCookie := f.pairBrowser(t)

		// Obtain CSRF token from paired browser session.
		authReq := httptest.NewRequest(http.MethodGet, ManagementOrigin()+"/", nil)
		authReq.AddCookie(ownerCookie)
		session, err := f.holder.RuntimeForTest().auth.Browser(context.Background(), authReq)
		if err != nil {
			t.Fatal(err)
		}

		var injected atomic.Bool
		f.store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
			if injected.CompareAndSwap(false, true) {
				if err := tx.Commit(); err != nil {
					return fmt.Errorf("commit browser renew: %w", err)
				}
				return errors.New("simulated ambiguous browser mutation commit")
			}
			return tx.Commit()
		})
		defer f.store.SetAppCommitHookForTest(nil)

		genBefore := f.holder.Generation()
		form := "id=" + app.ID + "&action=renew&csrf=" + session.CSRF + "&return=" + URL(app.ID) + "%2F"
		mutReq := httptest.NewRequest(http.MethodPost, ManagementOrigin()+"/action", strings.NewReader(form))
		mutReq.Header.Set("Origin", ManagementOrigin())
		mutReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		mutReq.AddCookie(ownerCookie)
		mutRec := httptest.NewRecorder()
		f.holder.ServeHost(mutRec, mutReq, ManagementHost())
		if mutRec.Code != http.StatusServiceUnavailable {
			t.Fatalf("ambiguous browser mutation status = %d, want 503", mutRec.Code)
		}

		waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := f.holder.WaitReloaded(waitCtx, genBefore); err != nil {
			t.Fatalf("holder did not reload after ambiguous browser mutation: %v", err)
		}

		listRes, err := f.holder.Handle(context.Background(), Request{Action: "list"})
		if err != nil || len(listRes.Apps) != 1 {
			t.Fatalf("list after browser mutation reload = %+v, err=%v", listRes, err)
		}
		if listRes.Apps[0].Generation != 2 {
			t.Fatalf("renewed generation after reload = %d, want 2", listRes.Apps[0].Generation)
		}
	})
}

func TestDifferentPortServerUpdateFailureKeepsLiveRevisionServing(t *testing.T) {
	f := newUnifiedFixture(t)
	ownerCookie := f.pairBrowser(t)

	u1, d1 := f.uploadFiles(t, map[string]string{"app.txt": "v1"})
	res1, err := f.holder.Handle(context.Background(), Request{
		Action:   "create",
		Kind:     kindServer,
		Command:  "srv-v1",
		Port:     18201,
		UploadID: u1,
		Digest:   d1,
	})
	if err != nil {
		t.Fatal(err)
	}
	app := *res1.App
	vc := f.viewCookieFor(t, ownerCookie, app.ID)

	u2, d2 := f.uploadFiles(t, map[string]string{"app.txt": "v2-broken"})
	candidateEntered := make(chan struct{})
	releaseCandidate := make(chan struct{})
	f.workers.mu.Lock()
	f.workers.failStart = func(_ string, spec ServerSpec) error {
		if spec.Command == "srv-v2-broken" {
			close(candidateEntered)
			<-releaseCandidate
			return errors.New("candidate failed readiness on new port")
		}
		return nil
	}
	f.workers.mu.Unlock()

	updateErrCh := make(chan error, 1)
	go func() {
		_, err := f.holder.Handle(context.Background(), Request{
			Action:   "update",
			ID:       app.ID,
			Kind:     kindServer,
			Command:  "srv-v2-broken",
			Port:     18202,
			UploadID: u2,
			Digest:   d2,
		})
		updateErrCh <- err
	}()

	<-candidateEntered
	// While the different-port candidate is starting/failing, real HTTP requests
	// against the live old revision MUST keep succeeding uninterrupted!
	for range 5 {
		req := httptest.NewRequest(http.MethodGet, URL(app.ID)+"/?during=update", nil)
		req.AddCookie(vc)
		rec := httptest.NewRecorder()
		f.holder.ServeHost(rec, req, app.ID+"."+Domain())
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "srv-v1@") {
			t.Fatalf("during different-port candidate start: code=%d body=%q", rec.Code, rec.Body.String())
		}
	}
	close(releaseCandidate)

	if err := <-updateErrCh; err == nil {
		t.Fatal("broken different-port candidate update unexpectedly succeeded")
	}
	f.workers.mu.Lock()
	f.workers.failStart = nil
	stops := append([]string(nil), f.workers.stopCalls...)
	f.workers.mu.Unlock()
	for _, stopped := range stops {
		if stopped == app.ID+":"+app.Revision {
			t.Fatalf("working old revision %s was stopped during failed different-port update", stopped)
		}
	}

	// After the failed different-port update, the live old revision STILL serves!
	req := httptest.NewRequest(http.MethodGet, URL(app.ID)+"/?after=failure", nil)
	req.AddCookie(vc)
	rec := httptest.NewRecorder()
	f.holder.ServeHost(rec, req, app.ID+"."+Domain())
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "srv-v1@") {
		t.Fatalf("after failed different-port update: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestCleanupRetryDoesNotReleaseAnotherAppsPortReservation(t *testing.T) {
	f := newUnifiedFixture(t)
	const sharedPort = 18255

	// 1. Publish server app A on sharedPort.
	u1, d1 := f.uploadFiles(t, map[string]string{"app.txt": "app-a"})
	resA, err := f.holder.Handle(context.Background(), Request{
		Action:   "create",
		Kind:     kindServer,
		Command:  "srv-a",
		Port:     sharedPort,
		UploadID: u1,
		Digest:   d1,
	})
	if err != nil {
		t.Fatal(err)
	}
	appA := *resA.App

	// 2. Delete app A, but inject an ambiguous rollback on the second write tx
	//    (CompleteAppCleanupTx) so app A remains in pending cleanup after reload.
	var txCount atomic.Int32
	f.store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
		if txCount.Add(1) == 2 {
			_ = tx.Rollback()
			return errors.New("simulated ambiguous cleanup completion rollback")
		}
		return tx.Commit()
	})
	genBefore := f.holder.Generation()
	if _, err := f.holder.Handle(context.Background(), Request{Action: "delete", ID: appA.ID}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ambiguous cleanup delete returned %v, want ErrUnavailable", err)
	}
	f.store.SetAppCommitHookForTest(nil)

	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := f.holder.WaitReloaded(waitCtx, genBefore); err != nil {
		t.Fatalf("holder did not reload after ambiguous cleanup: %v", err)
	}

	// 3. Publish new server app B on the freed sharedPort.
	u2, d2 := f.uploadFiles(t, map[string]string{"app.txt": "app-b"})
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:   "create",
		Kind:     kindServer,
		Command:  "srv-b",
		Port:     sharedPort,
		UploadID: u2,
		Digest:   d2,
	}); err != nil {
		t.Fatalf("create app B on freed port %d failed: %v", sharedPort, err)
	}

	// 4. Sweep retries pending cleanup for app A; this MUST NOT release app B's port reservation.
	if err := f.holder.Sweep(context.Background()); err != nil {
		t.Fatalf("sweep retry cleanup failed: %v", err)
	}

	// 5. Attempting to publish app C on sharedPort MUST still be rejected as in use!
	u3, d3 := f.uploadFiles(t, map[string]string{"app.txt": "app-c"})
	if _, err := f.holder.Handle(context.Background(), Request{
		Action:   "create",
		Kind:     kindServer,
		Command:  "srv-c",
		Port:     sharedPort,
		UploadID: u3,
		Digest:   d3,
	}); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("create app C on app B's port returned %v, want already in use", err)
	}
}
