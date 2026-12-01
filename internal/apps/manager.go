package apps

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/transfer"
	"github.com/shaul/mesh/internal/webauth"
)

const (
	activitySlack         = time.Minute
	maxConcurrentRequests = 64
	maxCapacityWaiters    = 64
	capacityWaitTimeout   = 2 * time.Second
	capacityRetryInterval = 25 * time.Millisecond
	crockfordAlphabet     = "0123456789abcdefghjkmnpqrstvwxyz"
	actionRenew           = "renew"
	actionDelete          = "delete"
)

type appSnapshot struct {
	record        Record
	ws            workspaceState
	upstream      sockdiag.AttributedListener
	staticHandler http.Handler
}

type appEntry struct {
	label    string
	mu       sync.Mutex
	snapshot atomic.Pointer[appSnapshot]

	activeMu        sync.Mutex
	cancels         map[uint64]context.CancelFunc
	nextCancelID    uint64
	persistedExpiry int64
	pendingExpiry   int64
	flushing        bool
}

// Runtime is one live paired (SQLite app routes, webauth.Service) generation
// owned by Holder. Lock order: ownerGate -> appEntry.mu (label order) ->
// webauth mutex -> storage.Store.appWriterMu.
type Runtime struct {
	availableFlag
	holder  *Holder
	cfg     HolderConfig
	ownerID string
	auth    *webauth.Service
	users   sync.WaitGroup

	ownerGate sync.Mutex
	entriesMu sync.Mutex
	entries   map[string]*appEntry
	entryMap  atomic.Pointer[map[string]*appEntry]

	portsMu       sync.Mutex
	reservedPorts map[int]string
	nextPortGuard uint64

	slots           chan struct{}
	capacityWaiters chan struct{}
	transports      *upstreamPool

	downloadMu sync.Mutex
	downloads  map[string]*downloadSnap
}

func (h *Holder) loadRuntime(ctx context.Context) (*Runtime, error) {
	domains := domainpolicy.Domains()
	if len(domains) == 0 {
		return nil, errors.New("app: at least one deployment domain is required")
	}
	mgmtHosts := make([]string, 0, len(domains))
	for _, domain := range domains {
		mgmtHosts = append(mgmtHosts, managementLabel+"."+domain)
	}
	if err := h.cfg.Store.EnsureAppManagementHosts(ctx, mgmtHosts, h.ownerID); err != nil {
		return nil, fmt.Errorf("app: reserve management hosts: %w", err)
	}
	rows, err := h.cfg.Store.ListApps(ctx)
	if err != nil {
		return nil, fmt.Errorf("app: load apps from SQLite: %w", err)
	}
	rt := &Runtime{
		holder:          h,
		cfg:             h.cfg,
		ownerID:         h.ownerID,
		entries:         make(map[string]*appEntry, len(rows)),
		reservedPorts:   make(map[int]string),
		slots:           make(chan struct{}, maxConcurrentRequests),
		capacityWaiters: make(chan struct{}, maxCapacityWaiters),
		transports:      newUpstreamPool(),
		downloads:       make(map[string]*downloadSnap),
	}
	rt.available.Store(true)
	auth, err := webauth.NewWithSaver(ctx, h.cfg.Store, h.cfg.Now, rt.saveAuthState)
	if err != nil {
		rt.available.Store(false)
		return nil, fmt.Errorf("app: load browser auth: %w", err)
	}
	rt.auth = auth
	for _, row := range rows {
		entry := buildEntryFromRow(row)
		rt.entries[row.Label] = entry
		snap := entry.snapshot.Load()
		if snap.record.Status == statusActive && snap.record.Kind == kindServer && snap.ws.Port > 0 {
			rt.reservedPorts[snap.ws.Port] = appPortOwner(row.Label, snap.ws)
		}
	}
	rt.publishEntryMapLocked()
	if err := rt.reconcileFromSQLite(ctx, rows); err != nil {
		rt.available.Store(false)
		return nil, err
	}
	return rt, nil
}

func (r *Runtime) reconcileFromSQLite(ctx context.Context, rows []storage.AppRow) error {
	r.reconcileWorkspaces(rows)
	if r.cfg.Workers == nil {
		return nil
	}
	active := make(map[string]ServerSpec)
	for _, row := range rows {
		if row.Status != statusActive || row.Kind != kindServer {
			continue
		}
		ws := decodeWorkspace(row.WorkspaceJSON)
		if ws.Command == "" || ws.Port < 1024 || ws.Root == "" {
			continue
		}
		key := serverRouteKey(row.Label, ws)
		active[key] = ServerSpec{
			Command: ws.Command,
			Cwd:     ws.Root,
			Port:    ws.Port,
			Env:     r.appEnvironment(ws.Port, ws.Root, ws.Env),
		}
	}
	if err := r.cfg.Workers.ReconcileServers(ctx, active); err != nil {
		return fmt.Errorf("app: reconcile managed servers: %w", err)
	}
	return nil
}

func (r *Runtime) reconcileWorkspaces(rows []storage.AppRow) {
	if r.cfg.DataRoot == "" {
		return
	}
	appsDir := filepath.Join(r.cfg.DataRoot, "apps")
	entries, err := os.ReadDir(appsDir)
	if err != nil {
		return
	}
	keepByLabel := make(map[string]string, len(rows))
	for _, row := range rows {
		ws := decodeWorkspace(row.WorkspaceJSON)
		keepByLabel[row.Label] = ws.Root
	}
	for _, entry := range entries {
		label := entry.Name()
		if !entry.IsDir() || !ValidID(label) {
			continue
		}
		keepRoot, exists := keepByLabel[label]
		appDir := filepath.Join(appsDir, label)
		if !exists {
			_ = r.removeWorkload(appDir)
			continue
		}
		r.pruneLosingRevisions(appDir, keepRoot)
	}
}

func (r *Runtime) pruneLosingRevisions(appDir, keepRoot string) {
	if keepRoot == "" {
		return
	}
	keepCanon, err := canonicalPath(keepRoot)
	if err != nil {
		return
	}
	revs, err := os.ReadDir(appDir)
	if err != nil {
		return
	}
	for _, rev := range revs {
		candidate := filepath.Join(appDir, rev.Name())
		candCanon, err := canonicalPath(candidate)
		if err != nil || candCanon == keepCanon {
			continue
		}
		_ = r.removeWorkload(candidate)
	}
}

func serverRouteKey(label string, ws workspaceState) string {
	if ws.RouteSlot != "" {
		return label + ":" + ws.RouteSlot
	}
	return label
}

func staticAppHandler(label, root string) http.Handler {
	h, err := serve.Handler(serve.Service{Name: label, Kind: serve.Static, Target: root}, "/")
	if err != nil {
		return nil
	}
	return h
}

func buildEntryFromRow(row storage.AppRow) *appEntry {
	ws := decodeWorkspace(row.WorkspaceJSON)
	rec := recordFromRow(row)
	var staticHandler http.Handler
	if rec.Status == statusActive && rec.Ready && rec.Kind == kindStatic && ws.Root != "" {
		staticHandler = staticAppHandler(row.Label, ws.Root)
	}
	entry := &appEntry{
		label:           row.Label,
		cancels:         make(map[uint64]context.CancelFunc),
		persistedExpiry: row.ExpiresAt.UTC().UnixMilli(),
		pendingExpiry:   row.ExpiresAt.UTC().UnixMilli(),
	}
	entry.snapshot.Store(&appSnapshot{
		record:        rec,
		ws:            ws,
		staticHandler: staticHandler,
	})
	return entry
}

func recordFromRow(row storage.AppRow) Record {
	cleanup := ""
	if row.Status != statusActive {
		cleanup = cleanupPending
	}
	return Record{
		ID:         row.Label,
		Owner:      row.OwnerID,
		Kind:       row.Kind,
		Status:     row.Status,
		Cleanup:    cleanup,
		Revision:   row.Revision,
		Generation: row.Generation,
		ExpiresAt:  row.ExpiresAt.UTC(),
		Ready:      row.Ready,
	}
}

func (r *Runtime) publishEntryMapLocked() {
	copied := make(map[string]*appEntry, len(r.entries))
	for k, v := range r.entries {
		copied[k] = v
	}
	r.entryMap.Store(&copied)
}

func (r *Runtime) entryFor(id string) *appEntry {
	m := r.entryMap.Load()
	if m == nil {
		return nil
	}
	return (*m)[id]
}

func (r *Runtime) writeOpts() storage.AppWriteOptions {
	return storage.AppWriteOptions{
		CheckReady: func() error {
			if !r.available.Load() {
				return ErrUnavailable
			}
			return nil
		},
		OnAmbiguous: r.onAmbiguousCommit,
	}
}

// onAmbiguousCommit fences this runtime and signals Holder reload without
// acquiring auth, ownerGate, entry, or holder mutexes.
func (r *Runtime) onAmbiguousCommit() {
	r.markUnavailable()
	if r.holder != nil {
		r.holder.signalReload()
	}
}

func (r *Runtime) writeTx(ctx context.Context, op string, fn func(*sql.Tx) error) error {
	if err := r.cfg.Store.WithAppWriteTx(ctx, r.writeOpts(), fn); err != nil {
		return fmt.Errorf("app: %s: %w", op, err)
	}
	return nil
}

func (r *Runtime) saveAuthState(ctx context.Context, key string, data []byte) error {
	err := r.cfg.Store.SaveAppStateWithWriter(ctx, key, data, r.writeOpts())
	if errors.Is(err, storage.ErrAppAmbiguousCommit) {
		r.holder.signalReload()
		return ErrUnavailable
	}
	if err != nil {
		return fmt.Errorf("app: save auth state: %w", err)
	}
	return nil
}

// markUnavailable fences every subsequent SQLite write and cancels every active
// stream without acquiring ownerGate, webauth, or holder locks.
func (r *Runtime) markUnavailable() {
	if !r.available.Swap(false) {
		return
	}
	m := r.entryMap.Load()
	if m == nil {
		return
	}
	for _, entry := range *m {
		entry.cancelAll()
	}
}

func (r *Runtime) drainAndClose() {
	r.markUnavailable()
	r.users.Wait()
	r.closeDownloads()
	r.transports.closeAll()
}

func (e *appEntry) cancelAll() {
	e.activeMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(e.cancels))
	for id, fn := range e.cancels {
		cancels = append(cancels, fn)
		delete(e.cancels, id)
	}
	e.activeMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (e *appEntry) trackRequest(parent context.Context, gen uint64) (context.Context, func(), bool) {
	ctx, cancel := context.WithCancel(parent)
	e.activeMu.Lock()
	snap := e.snapshot.Load()
	if snap == nil || snap.record.Status != statusActive || snap.record.Generation != gen {
		e.activeMu.Unlock()
		cancel()
		return nil, nil, false
	}
	e.nextCancelID++
	id := e.nextCancelID
	e.cancels[id] = cancel
	e.activeMu.Unlock()
	release := sync.OnceFunc(func() {
		e.activeMu.Lock()
		delete(e.cancels, id)
		e.activeMu.Unlock()
		cancel()
	})
	return ctx, release, true
}

func (r *Runtime) admit(req *http.Request, id string) (*appEntry, *appSnapshot, *http.Request, func(), error) {
	if !r.available.Load() {
		return nil, nil, nil, nil, ErrUnavailable
	}
	entry := r.entryFor(id)
	if entry == nil {
		return nil, nil, nil, nil, errors.New("app: not found")
	}
	snap := entry.snapshot.Load()
	now := r.cfg.Now()
	if snap == nil || snap.record.Status != statusActive || !snap.record.Ready || !now.Before(snap.record.ExpiresAt) {
		return nil, nil, nil, nil, errors.New("app: inactive")
	}
	ctx, release, ok := entry.trackRequest(req.Context(), snap.record.Generation)
	if !ok {
		return nil, nil, nil, nil, errors.New("app: revision changed")
	}
	if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		r.recordActivity(ctx, entry, snap.record, now)
	}
	return entry, snap, req.WithContext(ctx), release, nil
}

func (r *Runtime) recordActivity(ctx context.Context, entry *appEntry, rec Record, now time.Time) {
	desired := now.Add(IdleTTL).UTC().UnixMilli()
	entry.activeMu.Lock()
	if desired > entry.pendingExpiry {
		entry.pendingExpiry = desired
	}
	shouldFlush := !entry.flushing && entry.pendingExpiry > entry.persistedExpiry+activitySlack.Milliseconds()
	targetMS := entry.pendingExpiry
	if shouldFlush {
		entry.flushing = true
	}
	entry.activeMu.Unlock()

	if targetMS > rec.ExpiresAt.UTC().UnixMilli() {
		r.updateSnapshotExpiry(entry, rec.Generation, time.UnixMilli(targetMS).UTC())
	}
	if !shouldFlush {
		return
	}

	updated, err := r.cfg.Store.TouchAppDeadline(ctx, rec.ID, rec.Owner, rec.Generation, time.UnixMilli(targetMS).UTC(), r.writeOpts())
	entry.activeMu.Lock()
	entry.flushing = false
	if err == nil && updated && targetMS > entry.persistedExpiry {
		entry.persistedExpiry = targetMS
	}
	entry.activeMu.Unlock()
	if errors.Is(err, storage.ErrAppAmbiguousCommit) {
		r.holder.signalReload()
		return
	}
	if err == nil && updated {
		r.updateSnapshotExpiry(entry, rec.Generation, time.UnixMilli(targetMS).UTC())
	}
}

func (r *Runtime) updateSnapshotExpiry(entry *appEntry, gen uint64, expiresAt time.Time) {
	for {
		old := entry.snapshot.Load()
		if old == nil || old.record.Generation != gen || !expiresAt.After(old.record.ExpiresAt) {
			return
		}
		copied := *old
		copied.record.ExpiresAt = expiresAt
		if entry.snapshot.CompareAndSwap(old, &copied) {
			return
		}
	}
}

func (r *Runtime) handle(ctx context.Context, q Request) (Result, error) {
	switch q.Action {
	case "list":
		return r.handleList(), nil
	case "inspect":
		return r.handleInspect(q)
	case "download":
		return r.downloadChunk(ctx, q)
	case "browser.inspect":
		return r.handleBrowserInspect(ctx, q)
	case "browser.list":
		return r.handleBrowserList(ctx)
	case "upload.begin":
		return r.handleUploadBegin(ctx, q)
	case "upload.chunk":
		return r.handleUploadChunk(ctx, q)
	case "create":
		return r.handleCreate(ctx, q)
	case "update":
		return r.handleUpdate(ctx, q)
	case actionRenew:
		return r.handleRenew(ctx, q)
	case actionDelete:
		return r.handleDelete(ctx, q)
	case "browser.approve":
		return r.handleBrowserApprove(ctx, q)
	case "browser.revoke":
		return r.handleBrowserRevoke(ctx, q)
	default:
		return Result{}, fmt.Errorf("app: unknown action %q", q.Action)
	}
}

func (r *Runtime) handleList() Result {
	m := r.entryMap.Load()
	out := make([]Record, 0)
	if m != nil {
		for _, entry := range *m {
			snap := entry.snapshot.Load()
			if snap != nil && snap.record.Owner == r.ownerID {
				out = append(out, snap.record)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return Result{Apps: out}
}

func (r *Runtime) handleInspect(q Request) (Result, error) {
	if !ValidID(q.ID) {
		return Result{}, errors.New("app: invalid app ID")
	}
	entry := r.entryFor(q.ID)
	if entry == nil {
		return Result{}, errors.New("app: app not found for this owner")
	}
	snap := entry.snapshot.Load()
	if snap == nil || snap.record.Owner != r.ownerID {
		return Result{}, errors.New("app: app not found for this owner")
	}
	rec := snap.record
	rtInfo := &RuntimeInfo{
		Phase:     snap.ws.Phase,
		SessionID: snap.ws.SessionID,
		Command:   snap.ws.Command,
		Port:      snap.ws.Port,
		Root:      snap.ws.Root,
		Failure:   snap.ws.Failure,
		Problem:   snap.ws.Problem,
	}
	return Result{App: &rec, Runtime: rtInfo, MaxBytes: snap.ws.MaxBytes}, nil
}

func (r *Runtime) handleBrowserInspect(ctx context.Context, q Request) (Result, error) {
	info, err := r.auth.Inspect(ctx, q.Code)
	if err != nil {
		return Result{}, fmt.Errorf("app: inspect pending browser: %w", err)
	}
	return Result{Pairing: &info}, nil
}

func (r *Runtime) handleBrowserList(ctx context.Context) (Result, error) {
	browsers, err := r.auth.List(ctx, r.ownerID)
	if err != nil {
		return Result{}, fmt.Errorf("app: list browsers: %w", err)
	}
	raw, err := json.Marshal(browsers)
	if err != nil {
		return Result{}, fmt.Errorf("app: encode browsers: %w", err)
	}
	return Result{Browsers: raw}, nil
}

func (r *Runtime) checkReceipt(ctx context.Context, token, digest string) (uint64, *Result, error) {
	if token == "" {
		return 0, nil, nil
	}
	if !ValidRequestToken(token) {
		return 0, nil, errors.New("app: invalid request token")
	}
	receipt, ok, err := r.cfg.Store.GetOwnerReceipt(ctx, r.ownerID)
	if err != nil {
		return 0, nil, fmt.Errorf("app: inspect owner receipt: %w", err)
	}
	if !ok {
		return 1, nil, nil
	}
	if receipt.RequestID != token {
		return receipt.Sequence + 1, nil, nil
	}
	if receipt.BodyDigest != digest {
		return 0, nil, ErrRequestConflict
	}
	if receipt.ErrorText != "" {
		return 0, nil, errors.New(receipt.ErrorText)
	}
	var cached Result
	if len(receipt.ResultJSON) > 0 && string(receipt.ResultJSON) != "{}" {
		if err := json.Unmarshal(receipt.ResultJSON, &cached); err != nil {
			return 0, nil, fmt.Errorf("app: decode owner receipt: %w", err)
		}
	}
	return receipt.Sequence, &cached, nil
}

func (r *Runtime) makeReceipt(token, digest string, seq uint64, res Result) (*storage.AppOwnerReceipt, error) {
	if token == "" {
		return nil, nil
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, fmt.Errorf("app: encode owner receipt: %w", err)
	}
	return &storage.AppOwnerReceipt{
		OwnerID:    r.ownerID,
		Sequence:   seq,
		RequestID:  token,
		BodyDigest: digest,
		ResultJSON: raw,
	}, nil
}

func (r *Runtime) handleUploadBegin(ctx context.Context, q Request) (Result, error) {
	r.ownerGate.Lock()
	defer r.ownerGate.Unlock()
	if !q.MaxBytes.Valid() {
		return Result{}, errors.New("app: invalid max source size")
	}
	if err := r.ensureDataRoot(); err != nil {
		return Result{}, err
	}
	uploads, err := r.cfg.Store.ListAppUploads(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("app: list uploads: %w", err)
	}
	now := r.cfg.Now()
	active := 0
	for _, u := range uploads {
		if u.OwnerID == r.ownerID && now.Before(u.ExpiresAt) && u.AppLabel == "" {
			active++
		}
	}
	if active >= maxActiveUploads {
		return Result{}, errors.New("app: too many active uploads")
	}
	uploadID, err := RandomToken()
	if err != nil {
		return Result{}, fmt.Errorf("app: generate upload ID: %w", err)
	}
	file, err := os.OpenFile(r.uploadPath(uploadID), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return Result{}, fmt.Errorf("app: create upload file: %w", err)
	}
	_ = file.Close()
	row := storage.AppUploadRow{
		UploadID:  uploadID,
		OwnerID:   r.ownerID,
		ExpiresAt: now.Add(uploadTTL),
		StateJSON: encodeUploadState(uploadState{MaxBytes: q.MaxBytes}),
	}
	err = r.writeTx(ctx, "begin upload", func(tx *sql.Tx) error {
		return storage.UpsertAppUploadTx(ctx, tx, row)
	})
	if err != nil {
		_ = os.Remove(r.uploadPath(uploadID))
		return Result{}, err
	}
	return Result{UploadID: uploadID}, nil
}

func (r *Runtime) handleUploadChunk(ctx context.Context, q Request) (Result, error) {
	r.ownerGate.Lock()
	defer r.ownerGate.Unlock()
	if !ValidRequestToken(q.UploadID) {
		return Result{}, errors.New("app: invalid upload ID")
	}
	if len(q.Data) > ChunkSize || q.Offset < 0 {
		return Result{}, errors.New("app: invalid upload chunk")
	}
	row, ok, err := r.cfg.Store.GetAppUpload(ctx, q.UploadID)
	if err != nil {
		return Result{}, fmt.Errorf("app: read upload: %w", err)
	}
	if !ok || row.OwnerID != r.ownerID {
		return Result{}, errors.New("app: upload not found")
	}
	if !r.cfg.Now().Before(row.ExpiresAt) {
		return Result{}, errors.New("app: upload expired")
	}
	st := decodeUploadState(row.StateJSON)
	if st.Completed || row.AppLabel != "" {
		return Result{}, errors.New("app: upload already completed")
	}
	policy := transfer.ChunkPolicy{MaxBytes: st.MaxBytes.Bytes(), AllowEmpty: true}
	if err := transfer.ValidateChunk(q.Offset, st.Size, len(q.Data), policy); err != nil {
		return Result{}, mapAppChunkError(err, q.Offset, st.Size)
	}
	file, err := os.OpenFile(r.uploadPath(q.UploadID), os.O_WRONLY, 0o600)
	if err != nil {
		return Result{}, fmt.Errorf("app: open upload file: %w", err)
	}
	nextSize, writeErr := transfer.StageChunkAt(file, q.Offset, st.Size, q.Data, policy)
	closeErr := file.Close()
	if writeErr != nil {
		return Result{}, mapAppChunkError(writeErr, q.Offset, st.Size)
	}
	if closeErr != nil {
		return Result{}, fmt.Errorf("app: close upload file: %w", closeErr)
	}
	st.Size = nextSize
	row.StateJSON = encodeUploadState(st)
	err = r.writeTx(ctx, "begin upload", func(tx *sql.Tx) error {
		return storage.UpsertAppUploadTx(ctx, tx, row)
	})
	if err != nil {
		return Result{}, err
	}
	return Result{UploadID: q.UploadID}, nil
}

func (r *Runtime) handleCreate(ctx context.Context, q Request) (Result, error) {
	if err := validateRecipe(q); err != nil {
		return Result{}, err
	}
	if !ValidRequestToken(q.UploadID) || len(q.Digest) != 64 {
		return Result{}, errors.New("app: create requires uploadId and sha256 digest")
	}
	r.ownerGate.Lock()
	defer r.ownerGate.Unlock()

	bodyDigest := requestBodyDigest(q)
	seq, replayed, err := r.checkReceipt(ctx, q.RequestToken, bodyDigest)
	if err != nil || replayed != nil {
		if replayed != nil {
			return *replayed, nil
		}
		return Result{}, err
	}
	upload, recipeDigest, retryRes, err := r.loadFreshUpload(ctx, q, "")
	if err != nil || retryRes != nil {
		if retryRes != nil {
			return *retryRes, nil
		}
		return Result{}, err
	}
	return r.createFromUploadLocked(ctx, q, upload, bodyDigest, recipeDigest, seq)
}

func (r *Runtime) loadFreshUpload(ctx context.Context, q Request, expectedLabel string) (storage.AppUploadRow, string, *Result, error) {
	upload, ok, err := r.cfg.Store.GetAppUpload(ctx, q.UploadID)
	if err != nil {
		return storage.AppUploadRow{}, "", nil, fmt.Errorf("app: inspect upload: %w", err)
	}
	if !ok || upload.OwnerID != r.ownerID {
		return storage.AppUploadRow{}, "", nil, errors.New("app: upload not found")
	}
	recipeDigest := recipeHash(q)
	if upload.AppLabel != "" {
		if expectedLabel != "" && upload.AppLabel != expectedLabel {
			return storage.AppUploadRow{}, "", nil, ErrRequestConflict
		}
		res, err := r.resolveUploadRetry(ctx, upload, recipeDigest)
		if err != nil {
			return storage.AppUploadRow{}, "", nil, err
		}
		return upload, recipeDigest, &res, nil
	}
	if !r.cfg.Now().Before(upload.ExpiresAt) {
		return storage.AppUploadRow{}, "", nil, errors.New("app: upload expired")
	}
	return upload, recipeDigest, nil, nil
}

func (r *Runtime) createFromUploadLocked(
	ctx context.Context,
	q Request,
	upload storage.AppUploadRow,
	bodyDigest, recipeDigest string,
	seq uint64,
) (Result, error) {
	if err := r.ensureDataRoot(); err != nil {
		return Result{}, err
	}
	st := decodeUploadState(upload.StateJSON)
	if err := verifyArchiveDigest(ctx, r.uploadPath(q.UploadID), q.Digest); err != nil {
		return Result{}, err
	}
	kind := normalizedKind(q.Kind)
	if kind == kindServer {
		if err := r.checkServerHosting(q.Port); err != nil {
			return Result{}, err
		}
	}
	staged, err := r.stageAndSetup(ctx, q.UploadID, "", q, st.MaxBytes)
	if err != nil {
		return Result{}, err
	}
	defer staged.cleanup()

	label, err := r.pickFreshLabel(ctx)
	if err != nil {
		return Result{}, err
	}
	rev := q.Digest[:16]
	targetRoot, err := publishStagedWorkspace(r.cfg.DataRoot, label, rev, staged)
	if err != nil {
		return Result{}, err
	}

	ws := workspaceState{
		MaxBytes: st.MaxBytes,
		Root:     targetRoot,
		Command:  q.Command,
		Port:     q.Port,
		Env:      slices.Clone(q.Env),
		Phase:    phaseReady,
	}
	if kind == kindServer {
		ws.RouteSlot = rev
	}
	running, releasePort, err := r.startCreatedServer(ctx, label, kind, targetRoot, &ws)
	if err != nil {
		return Result{}, err
	}
	return r.commitCreatedApp(ctx, q, label, kind, rev, ws, upload, st, bodyDigest, recipeDigest, seq, running, releasePort)
}

func publishStagedWorkspace(dataRoot, label, rev string, staged *stagedWorkspace) (string, error) {
	targetRoot := filepath.Join(dataRoot, "apps", label, rev)
	if err := os.MkdirAll(filepath.Dir(targetRoot), 0o700); err != nil {
		return "", fmt.Errorf("app: create app directory: %w", err)
	}
	if err := os.Rename(staged.path, targetRoot); err != nil {
		return "", fmt.Errorf("app: publish workspace: %w", err)
	}
	staged.moved = true
	return targetRoot, nil
}

func (r *Runtime) startCreatedServer(ctx context.Context, label, kind, targetRoot string, ws *workspaceState) (ServerRunning, func(), error) {
	if kind != kindServer {
		return ServerRunning{}, nil, nil
	}
	releasePort, err := r.reservePort(ws.Port, appPortOwner(label, *ws))
	if err != nil {
		_ = r.removeWorkload(filepath.Dir(targetRoot))
		return ServerRunning{}, nil, err
	}
	running, err := r.startManagedServer(ctx, serverRouteKey(label, *ws), *ws)
	if err != nil {
		releasePort()
		_ = r.removeWorkload(filepath.Dir(targetRoot))
		return ServerRunning{}, nil, err
	}
	ws.SessionID = running.SessionID
	return running, releasePort, nil
}

func (r *Runtime) commitCreatedApp(
	ctx context.Context,
	q Request,
	label, kind, rev string,
	ws workspaceState,
	upload storage.AppUploadRow,
	st uploadState,
	bodyDigest, recipeDigest string,
	seq uint64,
	running ServerRunning,
	releasePort func(),
) (Result, error) {
	expiresAt := r.cfg.Now().Add(IdleTTL).UTC()
	appRow := storage.AppRow{
		Label:         label,
		OwnerID:       r.ownerID,
		Kind:          kind,
		Status:        statusActive,
		Ready:         true,
		Revision:      rev,
		Generation:    1,
		ExpiresAt:     expiresAt,
		WorkspaceJSON: encodeWorkspace(ws),
	}
	rec := recordFromRow(appRow)
	res := Result{
		App:      &rec,
		MaxBytes: st.MaxBytes,
		Runtime: &RuntimeInfo{
			Phase:     ws.Phase,
			SessionID: ws.SessionID,
			Command:   ws.Command,
			Port:      ws.Port,
			Root:      ws.Root,
		},
	}
	st.Completed = true
	st.Record = &rec
	upload.RecipeDigest = recipeDigest
	upload.AppLabel = label
	upload.StateJSON = encodeUploadState(st)
	receipt, err := r.makeReceipt(q.RequestToken, bodyDigest, seq, res)
	if err != nil {
		r.rollbackFailedCreate(ctx, label, kind, ws, releasePort)
		return Result{}, err
	}
	hostnames := currentHostnamesFor(label)
	err = r.writeTx(ctx, "allocate app", func(tx *sql.Tx) error {
		return storage.AllocateAppTx(ctx, tx, appRow, hostnames, &upload, receipt)
	})
	if err != nil {
		if !errors.Is(err, storage.ErrAppAmbiguousCommit) {
			r.rollbackFailedCreate(ctx, label, kind, ws, releasePort)
		}
		return Result{}, err
	}
	_ = os.Remove(r.uploadPath(q.UploadID))
	r.installEntry(appRow, running.Upstream)
	return res, nil
}

func (r *Runtime) rollbackFailedCreate(ctx context.Context, label, kind string, ws workspaceState, releasePort func()) {
	if kind == kindServer && r.cfg.Workers != nil {
		_ = r.cfg.Workers.StopServer(ctx, serverRouteKey(label, ws))
	}
	if releasePort != nil {
		releasePort()
	}
	_ = r.removeWorkload(filepath.Dir(ws.Root))
}

func (r *Runtime) resolveUploadRetry(ctx context.Context, upload storage.AppUploadRow, recipeDigest string) (Result, error) {
	if upload.RecipeDigest != recipeDigest {
		return Result{}, ErrRequestConflict
	}
	st := decodeUploadState(upload.StateJSON)
	if entry := r.entryFor(upload.AppLabel); entry != nil {
		snap := entry.snapshot.Load()
		if snap != nil && snap.record.Owner == r.ownerID {
			rec := snap.record
			return Result{App: &rec, MaxBytes: snap.ws.MaxBytes}, nil
		}
	}
	if st.Record != nil {
		rec := *st.Record
		return Result{App: &rec, MaxBytes: st.MaxBytes}, nil
	}
	labelRow, ok, err := r.cfg.Store.GetAppLabel(ctx, upload.AppLabel)
	if err != nil {
		return Result{}, fmt.Errorf("app: resolve upload retry: %w", err)
	}
	if !ok || labelRow.OwnerID != r.ownerID {
		return Result{}, ErrRequestConflict
	}
	rec := Record{ID: labelRow.Label, Owner: labelRow.OwnerID, Status: labelRow.FinalStatus}
	return Result{App: &rec, MaxBytes: st.MaxBytes}, nil
}

func (r *Runtime) handleUpdate(ctx context.Context, q Request) (Result, error) {
	if !ValidID(q.ID) {
		return Result{}, errors.New("app: invalid app ID")
	}
	if err := validateRecipe(q); err != nil {
		return Result{}, err
	}
	if !ValidRequestToken(q.UploadID) || len(q.Digest) != 64 {
		return Result{}, errors.New("app: update requires uploadId and sha256 digest")
	}
	r.ownerGate.Lock()
	defer r.ownerGate.Unlock()

	bodyDigest := requestBodyDigest(q)
	seq, replayed, err := r.checkReceipt(ctx, q.RequestToken, bodyDigest)
	if err != nil || replayed != nil {
		if replayed != nil {
			return *replayed, nil
		}
		return Result{}, err
	}
	upload, recipeDigest, retryRes, err := r.loadFreshUpload(ctx, q, q.ID)
	if err != nil || retryRes != nil {
		if retryRes != nil {
			return *retryRes, nil
		}
		return Result{}, err
	}
	entry := r.entryFor(q.ID)
	if entry == nil {
		return Result{}, errors.New("app: app not found for this owner")
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return r.updateLocked(ctx, entry, q, upload, bodyDigest, recipeDigest, seq, r.cfg.Now())
}

func (r *Runtime) updateLocked(
	ctx context.Context,
	entry *appEntry,
	q Request,
	upload storage.AppUploadRow,
	bodyDigest, recipeDigest string,
	seq uint64,
	now time.Time,
) (Result, error) {
	oldSnap, newKind, samePort, err := r.validateUpdateTarget(ctx, entry, q)
	if err != nil {
		return Result{}, err
	}
	st := decodeUploadState(upload.StateJSON)
	staged, setupOut, err := r.stageAndSetupWithOutput(ctx, q.UploadID, q.ID, q, st.MaxBytes)
	if err != nil {
		r.recordSetupFailureLocked(ctx, entry, oldSnap, q.UploadID, err, setupOut, now)
		return Result{}, err
	}
	defer staged.cleanup()

	rev := nextRevisionID(q.Digest, oldSnap.record.Revision)
	newRoot, err := publishStagedWorkspace(r.cfg.DataRoot, q.ID, rev, staged)
	if err != nil {
		return Result{}, err
	}
	newWS := workspaceState{
		MaxBytes: st.MaxBytes,
		Root:     newRoot,
		Command:  q.Command,
		Port:     q.Port,
		Env:      slices.Clone(q.Env),
		Phase:    phaseReady,
	}
	if newKind == kindServer {
		newWS.RouteSlot = rev
	}
	running, releaseNewPort, err := r.switchServerRevisionLocked(ctx, entry, q.ID, oldSnap, newKind, newWS, samePort)
	if err != nil {
		_ = r.removeWorkload(newRoot)
		return Result{}, err
	}
	newWS.SessionID = running.SessionID
	return r.commitUpdatedAppLocked(ctx, entry, oldSnap, q, newKind, rev, newWS, upload, st, bodyDigest, recipeDigest, seq, now, running, samePort, releaseNewPort)
}

func (r *Runtime) validateUpdateTarget(ctx context.Context, entry *appEntry, q Request) (*appSnapshot, string, bool, error) {
	oldSnap := entry.snapshot.Load()
	if oldSnap == nil || oldSnap.record.Owner != r.ownerID || oldSnap.record.Status != statusActive {
		return nil, "", false, errors.New("app: app is not active")
	}
	if q.ExpectedGeneration != 0 && oldSnap.record.Generation != q.ExpectedGeneration {
		return nil, "", false, ErrRequestConflict
	}
	if err := verifyArchiveDigest(ctx, r.uploadPath(q.UploadID), q.Digest); err != nil {
		return nil, "", false, err
	}
	newKind := normalizedKind(q.Kind)
	samePort := oldSnap.record.Kind == kindServer && newKind == kindServer && oldSnap.ws.Port == q.Port
	if newKind == kindServer && !samePort {
		if err := r.checkServerHosting(q.Port); err != nil {
			return nil, "", false, err
		}
	}
	return oldSnap, newKind, samePort, nil
}

func nextRevisionID(digest, previous string) string {
	rev := digest[:16]
	if rev == previous {
		return digest[:20]
	}
	return rev
}

func (r *Runtime) commitUpdatedAppLocked(
	ctx context.Context,
	entry *appEntry,
	oldSnap *appSnapshot,
	q Request,
	newKind, rev string,
	newWS workspaceState,
	upload storage.AppUploadRow,
	st uploadState,
	bodyDigest, recipeDigest string,
	seq uint64,
	now time.Time,
	running ServerRunning,
	samePort bool,
	releaseNewPort func(),
) (Result, error) {
	expiresAt := now.Add(IdleTTL).UTC()
	if oldSnap.record.ExpiresAt.After(expiresAt) {
		expiresAt = oldSnap.record.ExpiresAt
	}
	newRow := storage.AppRow{
		Label:         q.ID,
		OwnerID:       r.ownerID,
		Kind:          newKind,
		Status:        statusActive,
		Ready:         true,
		Revision:      rev,
		Generation:    oldSnap.record.Generation + 1,
		ExpiresAt:     expiresAt,
		WorkspaceJSON: encodeWorkspace(newWS),
	}
	rec := recordFromRow(newRow)
	res := Result{
		App:      &rec,
		MaxBytes: st.MaxBytes,
		Runtime: &RuntimeInfo{
			Phase:     newWS.Phase,
			SessionID: newWS.SessionID,
			Command:   newWS.Command,
			Port:      newWS.Port,
			Root:      newWS.Root,
		},
	}
	st.Completed = true
	st.Record = &rec
	upload.RecipeDigest = recipeDigest
	upload.AppLabel = q.ID
	upload.StateJSON = encodeUploadState(st)
	receipt, err := r.makeReceipt(q.RequestToken, bodyDigest, seq, res)
	if err != nil {
		r.rollbackFailedUpdate(ctx, entry, q.ID, oldSnap, newKind, newWS, samePort, releaseNewPort)
		return Result{}, err
	}
	err = r.writeTx(ctx, "update app", func(tx *sql.Tx) error {
		if err := storage.UpdateAppRowTx(ctx, tx, newRow, oldSnap.record.Generation); err != nil {
			return fmt.Errorf("update app row: %w", err)
		}
		if err := storage.UpsertAppUploadTx(ctx, tx, upload); err != nil {
			return fmt.Errorf("record upload completion: %w", err)
		}
		if receipt != nil {
			return storage.UpsertOwnerReceiptTx(ctx, tx, *receipt)
		}
		return nil
	})
	if err != nil {
		if !errors.Is(err, storage.ErrAppAmbiguousCommit) {
			r.rollbackFailedUpdate(ctx, entry, q.ID, oldSnap, newKind, newWS, samePort, releaseNewPort)
		}
		return Result{}, err
	}

	r.finalizeUpdateLocked(ctx, entry, oldSnap, newRow, newWS, running.Upstream, samePort)
	_ = os.Remove(r.uploadPath(q.UploadID))
	return res, nil
}

func (r *Runtime) switchServerRevisionLocked(
	ctx context.Context,
	entry *appEntry,
	label string,
	oldSnap *appSnapshot,
	newKind string,
	newWS workspaceState,
	samePort bool,
) (ServerRunning, func(), error) {
	if newKind != kindServer {
		return ServerRunning{}, nil, nil
	}
	var releaseNewPort func()
	if !samePort {
		var err error
		releaseNewPort, err = r.reservePort(newWS.Port, appPortOwner(label, newWS))
		if err != nil {
			return ServerRunning{}, nil, err
		}
	}
	oldKey := serverRouteKey(label, oldSnap.ws)
	newKey := serverRouteKey(label, newWS)
	if err := r.settleSharedPortBeforeStart(ctx, oldKey, samePort); err != nil {
		return ServerRunning{}, nil, err
	}
	running, err := r.startManagedServer(ctx, newKey, newWS)
	if err != nil {
		r.recoverFailedSwitchLocked(ctx, entry, oldKey, oldSnap, samePort, releaseNewPort)
		return ServerRunning{}, nil, err
	}
	return running, releaseNewPort, nil
}

func (r *Runtime) settleSharedPortBeforeStart(ctx context.Context, oldKey string, samePort bool) error {
	if !samePort || r.cfg.Workers == nil {
		return nil
	}
	if err := r.cfg.Workers.StopServer(ctx, oldKey); err != nil {
		return fmt.Errorf("app: settle previous worker on shared port: %w", err)
	}
	return nil
}

func (r *Runtime) recoverFailedSwitchLocked(
	ctx context.Context,
	entry *appEntry,
	oldKey string,
	oldSnap *appSnapshot,
	samePort bool,
	releaseNewPort func(),
) {
	if releaseNewPort != nil {
		releaseNewPort()
	}
	if !samePort || r.cfg.Workers == nil {
		return
	}
	if restored, err := r.startManagedServer(ctx, oldKey, oldSnap.ws); err == nil {
		r.updateSnapshotUpstream(entry, oldSnap.record.Generation, restored.Upstream)
	}
}

func (r *Runtime) rollbackFailedUpdate(
	ctx context.Context,
	entry *appEntry,
	label string,
	oldSnap *appSnapshot,
	newKind string,
	newWS workspaceState,
	samePort bool,
	releaseNewPort func(),
) {
	if newKind == kindServer && r.cfg.Workers != nil {
		_ = r.cfg.Workers.StopServer(ctx, serverRouteKey(label, newWS))
	}
	if releaseNewPort != nil {
		releaseNewPort()
	}
	if samePort && r.cfg.Workers != nil {
		if restored, err := r.startManagedServer(ctx, serverRouteKey(label, oldSnap.ws), oldSnap.ws); err == nil {
			r.updateSnapshotUpstream(entry, oldSnap.record.Generation, restored.Upstream)
		}
	}
	_ = r.removeWorkload(newWS.Root)
}

func (r *Runtime) finalizeUpdateLocked(
	ctx context.Context,
	entry *appEntry,
	oldSnap *appSnapshot,
	newRow storage.AppRow,
	newWS workspaceState,
	upstream sockdiag.AttributedListener,
	samePort bool,
) {
	var staticHandler http.Handler
	if newRow.Kind == kindStatic {
		staticHandler = staticAppHandler(newRow.Label, newWS.Root)
	}
	entry.snapshot.Store(&appSnapshot{
		record:        recordFromRow(newRow),
		ws:            newWS,
		upstream:      upstream,
		staticHandler: staticHandler,
	})
	entry.activeMu.Lock()
	entry.persistedExpiry = newRow.ExpiresAt.UTC().UnixMilli()
	entry.pendingExpiry = entry.persistedExpiry
	entry.activeMu.Unlock()
	entry.cancelAll()
	if oldSnap.upstream.Address.IsValid() {
		r.transports.drop(oldSnap.upstream)
	}
	r.reconcilePreviousServerLocked(ctx, oldSnap, newRow, newWS, samePort)
	if oldSnap.ws.Root != "" && oldSnap.ws.Root != newWS.Root {
		_ = r.removeWorkload(oldSnap.ws.Root)
	}
}

func (r *Runtime) reconcilePreviousServerLocked(ctx context.Context, oldSnap *appSnapshot, newRow storage.AppRow, newWS workspaceState, samePort bool) {
	if oldSnap.record.Kind != kindServer {
		return
	}
	if samePort && newRow.Kind == kindServer {
		r.transferPortOwner(newWS.Port, appPortOwner(newRow.Label, oldSnap.ws), appPortOwner(newRow.Label, newWS))
		return
	}
	if r.cfg.Workers != nil {
		_ = r.cfg.Workers.StopServer(ctx, serverRouteKey(newRow.Label, oldSnap.ws))
	}
	r.releasePort(oldSnap.ws.Port, appPortOwner(newRow.Label, oldSnap.ws))
}

func (r *Runtime) recordSetupFailureLocked(ctx context.Context, entry *appEntry, snap *appSnapshot, uploadID string, setupErr error, out string, now time.Time) {
	ws := snap.ws
	ws.Failure = &SetupFailure{
		UploadID:  uploadID,
		Error:     setupErr.Error(),
		Output:    trimFailureOutput(out),
		ExpiresAt: now.Add(time.Hour).UTC(),
	}
	row := storage.AppRow{
		Label:         snap.record.ID,
		OwnerID:       snap.record.Owner,
		Kind:          snap.record.Kind,
		Status:        snap.record.Status,
		Ready:         snap.record.Ready,
		Revision:      snap.record.Revision,
		Generation:    snap.record.Generation,
		ExpiresAt:     snap.record.ExpiresAt,
		WorkspaceJSON: encodeWorkspace(ws),
	}
	err := r.cfg.Store.WithAppWriteTx(ctx, r.writeOpts(), func(tx *sql.Tx) error {
		return storage.UpdateAppRowTx(ctx, tx, row, snap.record.Generation)
	})
	if err == nil {
		copied := *snap
		copied.ws = ws
		entry.snapshot.Store(&copied)
	}
}

func (r *Runtime) handleRenew(ctx context.Context, q Request) (Result, error) {
	if !ValidID(q.ID) {
		return Result{}, errors.New("app: invalid app ID")
	}
	r.ownerGate.Lock()
	defer r.ownerGate.Unlock()

	bodyDigest := requestBodyDigest(q)
	seq, replayed, err := r.checkReceipt(ctx, q.RequestToken, bodyDigest)
	if err != nil || replayed != nil {
		if replayed != nil {
			return *replayed, nil
		}
		return Result{}, err
	}
	entry := r.entryFor(q.ID)
	if entry == nil {
		return Result{}, errors.New("app: app not found for this owner")
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return r.renewLocked(ctx, entry, q, bodyDigest, seq)
}

func (r *Runtime) renewLocked(ctx context.Context, entry *appEntry, q Request, bodyDigest string, seq uint64) (Result, error) {
	snap := entry.snapshot.Load()
	if snap == nil || snap.record.Owner != r.ownerID || snap.record.Status != statusActive {
		return Result{}, errors.New("app: app is not active")
	}
	if q.ExpectedGeneration != 0 && snap.record.Generation != q.ExpectedGeneration {
		return Result{}, ErrRequestConflict
	}
	expiresAt := r.cfg.Now().Add(IdleTTL).UTC()
	if snap.record.ExpiresAt.After(expiresAt) {
		expiresAt = snap.record.ExpiresAt
	}
	nextRow := storage.AppRow{
		Label:         snap.record.ID,
		OwnerID:       snap.record.Owner,
		Kind:          snap.record.Kind,
		Status:        statusActive,
		Ready:         snap.record.Ready,
		Revision:      snap.record.Revision,
		Generation:    snap.record.Generation + 1,
		ExpiresAt:     expiresAt,
		WorkspaceJSON: encodeWorkspace(snap.ws),
	}
	rec := recordFromRow(nextRow)
	res := Result{App: &rec}
	receipt, err := r.makeReceipt(q.RequestToken, bodyDigest, seq, res)
	if err != nil {
		return Result{}, err
	}
	err = r.writeTx(ctx, "renew app", func(tx *sql.Tx) error {
		if err := storage.UpdateAppRowTx(ctx, tx, nextRow, snap.record.Generation); err != nil {
			return fmt.Errorf("update renewed row: %w", err)
		}
		if receipt != nil {
			return storage.UpsertOwnerReceiptTx(ctx, tx, *receipt)
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	copied := *snap
	copied.record = rec
	entry.snapshot.Store(&copied)
	entry.activeMu.Lock()
	entry.persistedExpiry = expiresAt.UnixMilli()
	entry.pendingExpiry = entry.persistedExpiry
	entry.activeMu.Unlock()
	return res, nil
}

func (r *Runtime) handleDelete(ctx context.Context, q Request) (Result, error) {
	if !ValidID(q.ID) {
		return Result{}, errors.New("app: invalid app ID")
	}
	r.ownerGate.Lock()
	defer r.ownerGate.Unlock()

	bodyDigest := requestBodyDigest(q)
	seq, replayed, err := r.checkReceipt(ctx, q.RequestToken, bodyDigest)
	if err != nil || replayed != nil {
		if replayed != nil {
			return *replayed, nil
		}
		return Result{}, err
	}
	entry := r.entryFor(q.ID)
	if entry == nil {
		return Result{}, errors.New("app: app not found for this owner")
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return r.withdrawAndCleanupLocked(ctx, entry, statusDeleted, q.ExpectedGeneration, q.RequestToken, bodyDigest, seq)
}

func (r *Runtime) withdrawAndCleanupLocked(
	ctx context.Context,
	entry *appEntry,
	finalStatus string,
	expectedGen uint64,
	token, bodyDigest string,
	seq uint64,
) (Result, error) {
	snap := entry.snapshot.Load()
	if snap == nil || snap.record.Owner != r.ownerID {
		return Result{}, errors.New("app: app not found for this owner")
	}
	if expectedGen != 0 && snap.record.Generation != expectedGen {
		return Result{}, ErrRequestConflict
	}
	ws := snap.ws
	ws.Phase = cleanupPending
	row := storage.AppRow{
		Label:         snap.record.ID,
		OwnerID:       snap.record.Owner,
		Kind:          snap.record.Kind,
		Status:        finalStatus,
		Ready:         false,
		Revision:      snap.record.Revision,
		Generation:    snap.record.Generation + 1,
		ExpiresAt:     snap.record.ExpiresAt,
		WorkspaceJSON: encodeWorkspace(ws),
	}
	rec := recordFromRow(row)
	res := Result{App: &rec}
	receipt, err := r.makeReceipt(token, bodyDigest, seq, res)
	if err != nil {
		return Result{}, err
	}
	if err := r.commitWithdrawalTx(ctx, row, snap.record.Generation, receipt); err != nil {
		return Result{}, err
	}
	entry.snapshot.Store(&appSnapshot{record: rec, ws: ws})
	entry.cancelAll()
	if snap.upstream.Address.IsValid() {
		r.transports.drop(snap.upstream)
	}
	if err := r.finishCleanupLocked(ctx, row, ws, snap.record.Kind == kindServer); err != nil {
		if errors.Is(err, storage.ErrAppAmbiguousCommit) {
			return Result{}, err
		}
		// Withdrawal and hostname retirement are already durably committed;
		// sweep retries cleanup until worker stop and workspace deletion finish.
		return res, nil //nolint:nilerr // durable withdrawal succeeded; deferred sweep finishes cleanup
	}
	rec.Cleanup = ""
	res.App = &rec
	return res, nil
}

func (r *Runtime) commitWithdrawalTx(ctx context.Context, row storage.AppRow, expectedGen uint64, receipt *storage.AppOwnerReceipt) error {
	return r.writeTx(ctx, "withdraw app", func(tx *sql.Tx) error {
		if err := storage.UpdateAppRowTx(ctx, tx, row, expectedGen); err != nil {
			return fmt.Errorf("mark withdrawn row: %w", err)
		}
		if _, err := storage.RetireAppHostnamesTx(ctx, tx, row.Label, row.OwnerID); err != nil {
			return fmt.Errorf("retire hostnames: %w", err)
		}
		if receipt != nil {
			return storage.UpsertOwnerReceiptTx(ctx, tx, *receipt)
		}
		return nil
	})
}

func (r *Runtime) finishCleanupLocked(ctx context.Context, row storage.AppRow, ws workspaceState, wasServer bool) error {
	if wasServer && r.cfg.Workers != nil {
		if err := r.cfg.Workers.StopServer(ctx, serverRouteKey(row.Label, ws)); err != nil {
			return fmt.Errorf("app: stop managed worker %s: %w", row.Label, err)
		}
	}
	if ws.Port > 0 && wasServer {
		r.releasePort(ws.Port, appPortOwner(row.Label, ws))
	}
	r.dropDownloadSnap(row.Label)
	if r.cfg.DataRoot != "" {
		appDir := filepath.Join(r.cfg.DataRoot, "apps", row.Label)
		if err := r.removeWorkload(appDir); err != nil {
			return err
		}
	}
	err := r.writeTx(ctx, "complete app cleanup", func(tx *sql.Tx) error {
		return storage.CompleteAppCleanupTx(ctx, tx, row.Label, row.OwnerID, row.Status, nil)
	})
	if err != nil {
		return err
	}
	r.removeEntry(row.Label)
	return nil
}

func (r *Runtime) handleBrowserApprove(ctx context.Context, q Request) (Result, error) {
	r.ownerGate.Lock()
	defer r.ownerGate.Unlock()

	bodyDigest := requestBodyDigest(q)
	seq, replayed, err := r.checkReceipt(ctx, q.RequestToken, bodyDigest)
	if err != nil || replayed != nil {
		if replayed != nil {
			return *replayed, nil
		}
		return Result{}, err
	}
	commitFn := r.browserAuthCommitter(q.RequestToken, bodyDigest, seq, Result{})
	if err := r.auth.ApproveWithCommit(ctx, q.Code, r.ownerID, commitFn); err != nil {
		return Result{}, fmt.Errorf("app: approve browser: %w", err)
	}
	return Result{}, nil
}

func (r *Runtime) handleBrowserRevoke(ctx context.Context, q Request) (Result, error) {
	r.ownerGate.Lock()
	defer r.ownerGate.Unlock()

	bodyDigest := requestBodyDigest(q)
	seq, replayed, err := r.checkReceipt(ctx, q.RequestToken, bodyDigest)
	if err != nil || replayed != nil {
		if replayed != nil {
			return *replayed, nil
		}
		return Result{}, err
	}
	commitFn := r.browserAuthCommitter(q.RequestToken, bodyDigest, seq, Result{})
	if err := r.auth.RevokeWithCommit(ctx, r.ownerID, q.BrowserID, commitFn); err != nil {
		return Result{}, fmt.Errorf("app: revoke browser: %w", err)
	}
	// Cancel active app streams so a revoked browser loses streaming access immediately.
	m := r.entryMap.Load()
	if m != nil {
		for _, entry := range *m {
			entry.cancelAll()
		}
	}
	return Result{}, nil
}

func (r *Runtime) browserAuthCommitter(token, bodyDigest string, seq uint64, res Result) webauth.CommitFunc {
	return func(ctx context.Context, key string, data []byte, opErr error) error {
		if token == "" {
			return r.cfg.Store.SaveAppStateWithWriter(ctx, key, data, r.writeOpts())
		}
		receipt, err := r.makeReceipt(token, bodyDigest, seq, res)
		if err != nil {
			return err
		}
		if opErr != nil {
			receipt.ErrorText = opErr.Error()
		}
		return r.cfg.Store.CommitBrowserAuthWithReceipt(ctx, key, data, *receipt, r.writeOpts())
	}
}

func (r *Runtime) sweep(ctx context.Context) error {
	now := r.cfg.Now()
	if err := r.sweepDueApps(ctx, now); err != nil {
		return err
	}
	if err := r.retryPendingCleanups(ctx); err != nil {
		return err
	}
	if err := r.pruneExpiredUploads(ctx, now); err != nil {
		return err
	}
	r.sweepStaging()
	return nil
}

func (r *Runtime) sweepDueApps(ctx context.Context, now time.Time) error {
	due, err := r.cfg.Store.ListDueAppLabels(ctx, now)
	if err != nil {
		return fmt.Errorf("app: list due apps: %w", err)
	}
	for _, label := range due {
		if err := r.expireAppIfDue(ctx, label, now); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) expireAppIfDue(ctx context.Context, label string, now time.Time) error {
	entry := r.entryFor(label)
	if entry == nil {
		return nil
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	snap := entry.snapshot.Load()
	if snap == nil || snap.record.Status != statusActive || now.Before(snap.record.ExpiresAt) {
		return nil
	}
	_, err := r.withdrawAndCleanupLocked(ctx, entry, statusExpired, snap.record.Generation, "", "", 0)
	if errors.Is(err, storage.ErrAppAmbiguousCommit) {
		return err
	}
	return nil
}

func (r *Runtime) retryPendingCleanups(ctx context.Context) error {
	m := r.entryMap.Load()
	if m == nil {
		return nil
	}
	labels := make([]string, 0)
	for label, entry := range *m {
		snap := entry.snapshot.Load()
		if snap != nil && snap.record.Status != statusActive {
			labels = append(labels, label)
		}
	}
	sort.Strings(labels)
	for _, label := range labels {
		if err := r.retryOnePendingCleanup(ctx, label); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) retryOnePendingCleanup(ctx context.Context, label string) error {
	entry := r.entryFor(label)
	if entry == nil {
		return nil
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	snap := entry.snapshot.Load()
	if snap == nil || snap.record.Status == statusActive {
		return nil
	}
	row := storage.AppRow{
		Label:   snap.record.ID,
		OwnerID: snap.record.Owner,
		Kind:    snap.record.Kind,
		Status:  snap.record.Status,
	}
	err := r.finishCleanupLocked(ctx, row, snap.ws, snap.record.Kind == kindServer)
	if errors.Is(err, storage.ErrAppAmbiguousCommit) {
		return err
	}
	return nil
}

func (r *Runtime) pruneExpiredUploads(ctx context.Context, now time.Time) error {
	uploads, err := r.cfg.Store.ListAppUploads(ctx)
	if err != nil {
		return nil //nolint:nilerr // best-effort upload pruning retries on next sweep
	}
	for _, u := range uploads {
		if now.Before(u.ExpiresAt) {
			continue
		}
		_ = os.Remove(r.uploadPath(u.UploadID))
		err := r.cfg.Store.WithAppWriteTx(ctx, r.writeOpts(), func(tx *sql.Tx) error {
			return storage.DeleteAppUploadTx(ctx, tx, u.UploadID)
		})
		if errors.Is(err, storage.ErrAppAmbiguousCommit) {
			return fmt.Errorf("app: prune expired upload %s: %w", u.UploadID, err)
		}
	}
	return nil
}

func (r *Runtime) guardService(_ context.Context, ports []int, root string) (func(), error) {
	if r.overlapsAppDataRoot(root) {
		return nil, errors.New("app: serve root overlaps temporary app data root")
	}
	r.portsMu.Lock()
	defer r.portsMu.Unlock()
	for _, p := range ports {
		if p > 0 && r.reservedPorts[p] != "" {
			return nil, fmt.Errorf("app: port %d is in use by a temporary app", p)
		}
	}
	r.nextPortGuard++
	owner := fmt.Sprintf("service:%d", r.nextPortGuard)
	for _, p := range ports {
		if p > 0 {
			r.reservedPorts[p] = owner
		}
	}
	return sync.OnceFunc(func() { r.releaseReservedPorts(ports, owner) }), nil
}

func (r *Runtime) overlapsAppDataRoot(root string) bool {
	if root == "" || r.cfg.DataRoot == "" {
		return false
	}
	appRoot, err := canonicalPath(r.cfg.DataRoot)
	if err != nil {
		return false
	}
	target, err := canonicalPath(root)
	if err != nil {
		return false
	}
	return pathWithin(appRoot, target) || pathWithin(target, appRoot)
}

func (r *Runtime) releaseReservedPorts(ports []int, owner string) {
	r.portsMu.Lock()
	defer r.portsMu.Unlock()
	for _, p := range ports {
		if p <= 0 {
			continue
		}
		if r.reservedPorts[p] == owner {
			delete(r.reservedPorts, p)
		}
	}
}

func (r *Runtime) checkServerHosting(port int) error {
	if r.cfg.CheckHosting != nil {
		if err := r.cfg.CheckHosting(port, ""); err != nil {
			return err
		}
	}
	r.portsMu.Lock()
	defer r.portsMu.Unlock()
	if r.reservedPorts[port] != "" {
		return fmt.Errorf("app: port %d is already in use", port)
	}
	return nil
}

func appPortOwner(label string, ws workspaceState) string {
	return "app:" + serverRouteKey(label, ws)
}

func (r *Runtime) reservePort(port int, owner string) (func(), error) {
	r.portsMu.Lock()
	defer r.portsMu.Unlock()
	if r.reservedPorts[port] != "" {
		return nil, fmt.Errorf("app: port %d is already in use", port)
	}
	r.reservedPorts[port] = owner
	return sync.OnceFunc(func() { r.releasePort(port, owner) }), nil
}

func (r *Runtime) transferPortOwner(port int, oldOwner, newOwner string) {
	if port <= 0 {
		return
	}
	r.portsMu.Lock()
	defer r.portsMu.Unlock()
	if r.reservedPorts[port] == oldOwner || r.reservedPorts[port] == "" {
		r.reservedPorts[port] = newOwner
	}
}

func (r *Runtime) releasePort(port int, owner string) {
	if port <= 0 {
		return
	}
	r.portsMu.Lock()
	defer r.portsMu.Unlock()
	if r.reservedPorts[port] == owner {
		delete(r.reservedPorts, port)
	}
}

func (r *Runtime) installEntry(row storage.AppRow, upstream sockdiag.AttributedListener) {
	entry := buildEntryFromRow(row)
	if upstream.Address.IsValid() {
		old := entry.snapshot.Load()
		copied := *old
		copied.upstream = upstream
		entry.snapshot.Store(&copied)
	}
	r.entriesMu.Lock()
	r.entries[row.Label] = entry
	r.publishEntryMapLocked()
	r.entriesMu.Unlock()
}

func (r *Runtime) removeEntry(label string) {
	r.entriesMu.Lock()
	delete(r.entries, label)
	r.publishEntryMapLocked()
	r.entriesMu.Unlock()
}

func (r *Runtime) dropDownloadSnap(id string) {
	r.downloadMu.Lock()
	defer r.downloadMu.Unlock()
	if snap := r.downloads[id]; snap != nil {
		_ = snap.file.Close()
		delete(r.downloads, id)
	}
}

func (r *Runtime) startManagedServer(ctx context.Context, label string, ws workspaceState) (ServerRunning, error) {
	if r.cfg.Workers == nil {
		return ServerRunning{}, errors.New("app: managed server workers are not configured")
	}
	spec := ServerSpec{
		Command: ws.Command,
		Cwd:     ws.Root,
		Port:    ws.Port,
		Env:     r.appEnvironment(ws.Port, ws.Root, ws.Env),
	}
	running, err := r.cfg.Workers.StartServer(ctx, label, spec)
	if err != nil {
		return ServerRunning{}, fmt.Errorf("app: start server: %w", err)
	}
	if !loopbackUpstream(running.Upstream.Address) {
		_ = r.cfg.Workers.StopServer(ctx, label)
		return ServerRunning{}, errors.New("app: server did not bind a verified loopback socket")
	}
	return running, nil
}

type stagedWorkspace struct {
	held  *heldStaging
	path  string
	moved bool
}

func (s *stagedWorkspace) cleanup() {
	if !s.moved && s.path != "" {
		_ = os.RemoveAll(s.path)
	}
	if s.held != nil {
		s.held.release()
	}
}

func (r *Runtime) stageAndSetup(ctx context.Context, uploadID, label string, q Request, limit SizeLimit) (*stagedWorkspace, error) {
	staged, _, err := r.stageAndSetupWithOutput(ctx, uploadID, label, q, limit)
	return staged, err
}

func (r *Runtime) stageAndSetupWithOutput(ctx context.Context, uploadID, label string, q Request, limit SizeLimit) (*stagedWorkspace, string, error) {
	held, err := r.lockStaging()
	if err != nil {
		return nil, "", err
	}
	sw := &stagedWorkspace{held: held, path: held.path}
	if err := unpack(ctx, r.uploadPath(uploadID), held.path, q.Digest, limit); err != nil {
		sw.cleanup()
		return nil, "", fmt.Errorf("app: extract archive: %w", err)
	}
	if q.Setup == "" {
		return sw, "", nil
	}
	if r.cfg.Workers == nil {
		sw.cleanup()
		return nil, "", errors.New("app: setup command requires managed workers")
	}
	setupLabel := label
	if setupLabel == "" {
		setupLabel = uploadID[:8]
	}
	out, err := r.cfg.Workers.RunSetup(ctx, setupLabel, q.Setup, held.path, r.appEnvironment(q.Port, held.path, q.Env))
	if err != nil {
		sw.cleanup()
		return nil, out, fmt.Errorf("app: setup failed: %w", err)
	}
	return sw, out, nil
}

func (r *Runtime) pickFreshLabel(ctx context.Context) (string, error) {
	for range 64 {
		label, err := randomLabel()
		if err != nil {
			return "", err
		}
		exists, err := r.cfg.Store.AppLabelExists(ctx, label)
		if err != nil {
			return "", fmt.Errorf("app: check label availability: %w", err)
		}
		if !exists {
			return label, nil
		}
	}
	return "", errors.New("app: could not allocate a fresh app label")
}

func randomLabel() (string, error) {
	var raw [4]byte
	for range 32 {
		if _, err := rand.Read(raw[:]); err != nil {
			return "", fmt.Errorf("app: generate label: %w", err)
		}
		var b [4]byte
		for i, v := range raw {
			b[i] = crockfordAlphabet[int(v)%len(crockfordAlphabet)]
		}
		label := string(b[:])
		if ValidID(label) {
			return label, nil
		}
	}
	return "", errors.New("app: failed to generate valid label")
}

func currentHostnamesFor(label string) []string {
	domains := domainpolicy.Domains()
	out := make([]string, 0, len(domains))
	for _, domain := range domains {
		out = append(out, label+"."+domain)
	}
	return out
}

func normalizedKind(kind string) string {
	if kind == "" {
		return kindStatic
	}
	return kind
}

func mapAppChunkError(err error, offset, expected int64) error {
	if errors.Is(err, transfer.ErrSizeLimit) || errors.Is(err, transfer.ErrOffsetOverflow) {
		return ErrArchiveTooLarge
	}
	if errors.Is(err, transfer.ErrOffsetMismatch) {
		return fmt.Errorf("app: unexpected upload offset %d (want %d)", offset, expected)
	}
	if errors.Is(err, transfer.ErrChunkTooLarge) {
		return errors.New("app: invalid upload chunk")
	}
	return fmt.Errorf("app: write upload chunk: %w", err)
}

func verifyArchiveDigest(ctx context.Context, path, expected string) error {
	err := transfer.VerifyPathDigest(ctx, path, expected, 0)
	if err == nil {
		return nil
	}
	if errors.Is(err, transfer.ErrDigestMismatch) || errors.Is(err, transfer.ErrInvalidDigest) {
		return errors.New("app: upload digest mismatch")
	}
	return fmt.Errorf("app: verify upload archive: %w", err)
}

func requestBodyDigest(q Request) string {
	payload, _ := json.Marshal(struct {
		Action             string    `json:"action"`
		ID                 string    `json:"id,omitempty"`
		Kind               string    `json:"kind,omitempty"`
		Command            string    `json:"command,omitempty"`
		Setup              string    `json:"setup,omitempty"`
		Port               int       `json:"port,omitempty"`
		Env                []string  `json:"env,omitempty"`
		UploadID           string    `json:"uploadId,omitempty"`
		Digest             string    `json:"digest,omitempty"`
		Code               string    `json:"code,omitempty"`
		BrowserID          string    `json:"browserId,omitempty"`
		MaxBytes           SizeLimit `json:"maxBytes,omitempty"`
		ExpectedGeneration uint64    `json:"expectedGeneration,omitempty"`
	}{
		Action:             q.Action,
		ID:                 q.ID,
		Kind:               normalizedKind(q.Kind),
		Command:            q.Command,
		Setup:              q.Setup,
		Port:               q.Port,
		Env:                q.Env,
		UploadID:           q.UploadID,
		Digest:             q.Digest,
		Code:               q.Code,
		BrowserID:          q.BrowserID,
		MaxBytes:           q.MaxBytes,
		ExpectedGeneration: q.ExpectedGeneration,
	})
	return digestBytes(payload)
}

func recipeHash(q Request) string {
	payload, _ := json.Marshal(struct {
		Action   string    `json:"action"`
		ID       string    `json:"id,omitempty"`
		Kind     string    `json:"kind,omitempty"`
		Command  string    `json:"command,omitempty"`
		Setup    string    `json:"setup,omitempty"`
		Port     int       `json:"port,omitempty"`
		Env      []string  `json:"env,omitempty"`
		Digest   string    `json:"digest,omitempty"`
		MaxBytes SizeLimit `json:"maxBytes,omitempty"`
	}{
		Action:   q.Action,
		ID:       q.ID,
		Kind:     normalizedKind(q.Kind),
		Command:  q.Command,
		Setup:    q.Setup,
		Port:     q.Port,
		Env:      q.Env,
		Digest:   q.Digest,
		MaxBytes: q.MaxBytes,
	})
	return digestBytes(payload)
}
