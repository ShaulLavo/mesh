package apps

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/storage"
)

const reloadRetryDelay = 100 * time.Millisecond

// HolderConfig configures the single unified temporary-app runtime and its
// reloadable SQLite + webauth holder.
type HolderConfig struct {
	Store         *storage.Store
	Key           ed25519.PrivateKey
	DataRoot      string
	Workers       ManagedWorkers
	CheckHosting  func(port int, root string) error
	ViewHostReady func(host string) bool
	Acquire       func(*http.Request, string) (func(), error)
	ClientIP      func(*http.Request) netip.Addr
	NetworkOwners func(context.Context, netip.Addr) ([]string, error)
	Now           func() time.Time
	ReportError   func(error)
	// TestReloadHook optionally pauses or observes reload completion in tests.
	TestReloadHook func(attempt int)
}

// Holder owns the live paired (Runtime, webauth.Service) instance, drains old
// users across ambiguous-commit reloads, and guarantees clean shutdown before
// SQLite closes.
type Holder struct {
	cfg      HolderConfig
	ownerID  string
	ctx      context.Context
	cancel   context.CancelFunc
	reloadCh chan struct{}
	done     chan struct{}

	mu      sync.Mutex
	closed  bool
	current *Runtime
	gen     uint64
	readyCh chan struct{}
}

// NewHolder loads route state and webauth together from SQLite and starts the
// background recovery loop for ambiguous commits.
func NewHolder(parent context.Context, cfg HolderConfig) (*Holder, error) {
	if domainpolicy.Primary() == "" {
		return nil, errors.New("app: deployment domain is required")
	}
	if cfg.Store == nil || len(cfg.Key) != ed25519.PrivateKeySize {
		return nil, errors.New("app: missing store or host signing key")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.ReportError == nil {
		cfg.ReportError = func(error) {}
	}
	ownerID := base64.RawURLEncoding.EncodeToString(cfg.Key.Public().(ed25519.PublicKey))
	ctx, cancel := context.WithCancel(parent)
	h := &Holder{
		cfg:      cfg,
		ownerID:  ownerID,
		ctx:      ctx,
		cancel:   cancel,
		reloadCh: make(chan struct{}, 1),
		done:     make(chan struct{}),
		readyCh:  make(chan struct{}),
	}
	rt, err := h.loadRuntime(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	h.current = rt
	h.gen = 1
	close(h.readyCh)
	go h.recoveryLoop()
	return h, nil
}

// OwnerID returns the canonical Ed25519 public identity of this publishing host.
func (h *Holder) OwnerID() string { return h.ownerID }

// HasHost reports whether host is a recognized private app or management host on
// any configured deployment domain. Recognized hosts remain recognized while the
// holder reloads so ingress checks run first and admitted callers get 503.
func (h *Holder) HasHost(host string) bool {
	label, _, accepted := domainpolicy.Label(host, false)
	if !accepted {
		return false
	}
	return label == managementLabel || ValidID(label)
}

// ServeHost handles an authenticated private app or management HTTP request.
// While the holder is unready, it serves no app data and invokes no auth methods,
// returning 503 Service Unavailable for recognized private hosts.
func (h *Holder) ServeHost(w http.ResponseWriter, r *http.Request, host string) bool {
	if !h.HasHost(host) {
		return false
	}
	rt, release, ok := h.acquire()
	if !ok {
		w.Header().Set(cacheControlHeader, cacheNoStore)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "app service temporarily unavailable", http.StatusServiceUnavailable)
		return true
	}
	defer release()
	return rt.serveHost(w, r, host)
}

// Handle executes one local or SSH owner control operation.
func (h *Holder) Handle(ctx context.Context, req Request) (Result, error) {
	rt, release, ok := h.acquire()
	if !ok {
		return Result{}, ErrUnavailable
	}
	defer release()
	res, err := rt.handle(ctx, req)
	if errors.Is(err, storage.ErrAppAmbiguousCommit) {
		h.signalReload()
		return Result{}, ErrUnavailable
	}
	return res, err
}

// Sweep expires due apps, completes pending cleanups, and prunes expired uploads.
func (h *Holder) Sweep(ctx context.Context) error {
	rt, release, ok := h.acquire()
	if !ok {
		return nil
	}
	defer release()
	err := rt.sweep(ctx)
	if errors.Is(err, storage.ErrAppAmbiguousCommit) {
		h.signalReload()
		return ErrUnavailable
	}
	return err
}

// GuardService verifies that a mesh serve route does not collide with active
// app ports or managed app roots and holds its ports while committing.
func (h *Holder) GuardService(ctx context.Context, ports []int, root string) (func(), error) {
	rt, release, ok := h.acquire()
	if !ok {
		return nil, ErrUnavailable
	}
	unhold, err := rt.guardService(ctx, ports, root)
	if err != nil {
		release()
		return nil, err
	}
	return func() {
		unhold()
		release()
	}, nil
}

// RuntimeForTest exposes the active runtime instance for white-box tests.
func (h *Holder) RuntimeForTest() *Runtime {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.current
}

// Generation returns the monotonically increasing published runtime generation.
func (h *Holder) Generation() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gen
}

// WaitReloaded waits until the holder has published a runtime with generation > afterGen.
func (h *Holder) WaitReloaded(ctx context.Context, afterGen uint64) error {
	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return ErrUnavailable
		}
		if h.current != nil && h.current.available.Load() && h.gen > afterGen {
			h.mu.Unlock()
			return nil
		}
		ch := h.readyCh
		h.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("app: wait for reload: %w", ctx.Err())
		}
	}
}

// Close marks the holder closed, cancels and drains every active request/stream,
// stops the recovery loop, and releases resources before SQLite closes.
func (h *Holder) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		<-h.done
		return
	}
	h.closed = true
	old := h.current
	h.current = nil
	h.mu.Unlock()

	h.cancel()
	if old != nil {
		old.markUnavailable()
		old.drainAndClose()
	}
	<-h.done
}

func (h *Holder) acquire() (*Runtime, func(), bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.current == nil || !h.current.available.Load() {
		return nil, nil, false
	}
	rt := h.current
	rt.users.Add(1)
	return rt, rt.users.Done, true
}

// signalReload requests an asynchronous reload without acquiring auth or app mutexes.
func (h *Holder) signalReload() {
	select {
	case h.reloadCh <- struct{}{}:
	default:
	}
}

func (h *Holder) recoveryLoop() {
	defer close(h.done)
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-h.reloadCh:
			h.performReload()
		}
	}
}

func (h *Holder) performReload() {
	h.mu.Lock()
	if h.closed || (h.current != nil && h.current.available.Load()) {
		h.mu.Unlock()
		return
	}
	old := h.current
	h.current = nil
	readyCh := make(chan struct{})
	h.readyCh = readyCh
	h.mu.Unlock()

	if old != nil {
		old.markUnavailable()
		old.drainAndClose()
	}

	for attempt := 1; ; attempt++ {
		if h.ctx.Err() != nil {
			close(readyCh)
			return
		}
		if h.cfg.TestReloadHook != nil {
			h.cfg.TestReloadHook(attempt)
		}
		fresh, err := h.loadRuntime(h.ctx)
		if err == nil {
			h.publishReloadedRuntime(fresh, readyCh)
			return
		}
		h.cfg.ReportError(fmt.Errorf("app: reload runtime from SQLite (attempt %d): %w", attempt, err))
		timer := time.NewTimer(reloadRetryDelay)
		select {
		case <-h.ctx.Done():
			timer.Stop()
			close(readyCh)
			return
		case <-timer.C:
		}
	}
}

func (h *Holder) publishReloadedRuntime(fresh *Runtime, readyCh chan struct{}) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		fresh.markUnavailable()
		fresh.drainAndClose()
		close(readyCh)
		return
	}
	h.current = fresh
	h.gen++
	close(readyCh)
	h.mu.Unlock()
}

// availableFlag is embedded on Runtime so ambiguous-commit checks stay lock-free.
type availableFlag struct {
	available atomic.Bool
}
