// Package usage owns the daemon quota cache and its demand-driven readers.
package usage

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

const (
	SourceClaude = "claude-local"
	SourceCodex  = "codex-native"

	resultAvailable   = "available"
	resultUnavailable = "unavailable"
	resultNeedsLogin  = "needs-login"

	minInterval     = 3 * time.Minute
	failureInterval = 5 * time.Minute
	collectTimeout  = 6 * time.Second
	waitTimeout     = 6500 * time.Millisecond
)

var ErrNeedsLogin = errors.New("usage source needs login")
var errAdmissionChanged = errors.New("usage admission changed while waiting for the cache writer")

// Source reads quota and checks its account binding without using a quota endpoint for identity.
type Source struct {
	ID          string
	Provider    string
	Identity    func(context.Context) (string, error)
	Read        func(context.Context) ([]protocol.UsageAccount, error)
	GuardedRead func(context.Context, func(launchIdentity) error) ([]protocol.UsageAccount, error)
}

type entry struct {
	Floor    *probeFloor             `json:"floor,omitempty"`
	Probe    *probeMarker            `json:"probe,omitempty"`
	Identity string                  `json:"identity"`
	Attempt  *time.Time              `json:"attempt"`
	RetryAt  *time.Time              `json:"retryAt"`
	Status   string                  `json:"status"`
	Accounts []protocol.UsageAccount `json:"accounts"`
}

type sourceView struct {
	identity string
	source   protocol.UsageSource
	accounts []protocol.UsageAccount
}

type job struct {
	done chan struct{}
	view sourceView
}

// Store has one writer, the daemon holding daemon.lock.
type Store struct {
	ctx         context.Context
	cancel      context.CancelFunc
	id          string
	now         func() time.Time
	waitBudget  time.Duration
	bootID      string
	bootElapsed func() (time.Duration, error)
	rearming    bool
	writeGate   chan struct{}
	persist     func(map[string]entry) error
	sources     []Source
	mu          sync.Mutex
	closed      bool
	cache       map[string]entry
	jobs        map[string]*job
	loadError   error
	workers     sync.WaitGroup
}

func newStore(ctx context.Context, id, file string, sources []Source, now func() time.Time) *Store {
	lifetime, cancel := context.WithCancel(ctx)
	cache, err := loadCache(file)
	return &Store{ctx: lifetime, cancel: cancel, id: id, now: now, waitBudget: waitTimeout, bootElapsed: antigravityBootElapsed,
		writeGate: make(chan struct{}, 1), persist: func(entries map[string]entry) error { return writeCache(file, entries) },
		sources: sources, cache: cache, loadError: err, jobs: make(map[string]*job)}
}

func (s *Store) Close() {
	s.mu.Lock()
	s.closed = true
	s.cancel()
	s.mu.Unlock()
	s.workers.Wait()
}

// Read joins eligible work. One reader's deadline does not end an attempt.
func (s *Store) Read(ctx context.Context, admit func() error) (protocol.UsageReport, error) {
	if err := ctx.Err(); err != nil {
		return protocol.UsageReport{}, fmt.Errorf("wait for usage: %w", err)
	}
	wait, cancel := context.WithTimeout(ctx, s.waitBudget)
	defer cancel()
	results := make([]chan sourceView, len(s.sources))
	for i, source := range s.sources {
		pending := s.start(source, admit) //nolint:contextcheck // Shared work uses the daemon lifetime, not the requesting viewer.
		results[i] = make(chan sourceView, 1)
		go func(out chan<- sourceView) {
			out <- readSourceView(wait, source, pending)
		}(results[i])
	}
	report := protocol.UsageReport{SchemaVersion: 1, CollectorID: s.id,
		Sources: make([]protocol.UsageSource, 0, len(results)), Accounts: []protocol.UsageAccount{}}
	for i, result := range results {
		source := s.sources[i]
		view := awaitSourceView(wait, source, result)
		if view.source.Status == "collecting" {
			view = s.collectingView(source)
		}
		report.Sources = append(report.Sources, view.source)
		report.Accounts = append(report.Accounts, view.accounts...)
	}
	if err := ctx.Err(); err != nil {
		return protocol.UsageReport{}, fmt.Errorf("wait for usage: %w", err)
	}
	report.GeneratedAt = s.now().UTC()
	return report, nil
}

func (s *Store) collectingView(source Source) sourceView {
	s.mu.Lock()
	cached := s.cache[source.ID]
	s.mu.Unlock()
	return makeView(source, entry{Attempt: cached.Attempt, RetryAt: cached.RetryAt}, "collecting")
}

func awaitSourceView(ctx context.Context, source Source, result <-chan sourceView) sourceView {
	select {
	case view := <-result:
		return view
	case <-ctx.Done():
	}
	select {
	case view := <-result:
		return view
	default:
		return makeView(source, entry{}, "collecting")
	}
}

func readSourceView(ctx context.Context, source Source, pending *job) sourceView {
	select {
	case <-pending.done:
	case <-ctx.Done():
		return makeView(source, entry{}, "collecting")
	}
	view := pending.view
	if view.identity == "" {
		return view
	}
	identity, err := source.Identity(ctx)
	if err != nil || identity != view.identity {
		view.source.Status = identityFailureStatus(err)
		view.accounts = nil
	}
	return view
}

func (s *Store) start(source Source, admit func() error) *job {
	s.mu.Lock()
	defer s.mu.Unlock()
	cached := s.cache[source.ID]
	if running := s.jobs[source.ID]; running != nil &&
		(cached.Probe == nil || cached.Probe.State != resultNeedsLogin) {
		return running
	}
	pending := &job{done: make(chan struct{})}
	if s.closed || s.ctx.Err() != nil || s.loadError != nil {
		pending.view = makeView(source, entry{}, "cache-error")
		close(pending.done)
		return pending
	}
	if status, settled := s.cacheStatus(source, cached); settled {
		pending.view = s.cachedView(source, cached, status)
		close(pending.done)
		return pending
	}
	s.jobs[source.ID] = pending
	s.workers.Go(func() {
		view := s.collect(source, admit)
		s.mu.Lock()
		defer s.mu.Unlock()
		pending.view = view
		delete(s.jobs, source.ID)
		close(pending.done)
	})
	return pending
}

func makeView(source Source, cached entry, status string) sourceView {
	return sourceView{
		identity: cached.Identity,
		source: protocol.UsageSource{ID: source.ID, Provider: source.Provider, Status: status,
			AttemptedAt: cached.Attempt, NextAttemptAt: cached.RetryAt},
		accounts: cached.Accounts,
	}
}

func (s *Store) collect(source Source, admit func() error) sourceView {
	ctx, cancel := context.WithTimeout(s.ctx, collectTimeout)
	defer cancel()
	if source.GuardedRead != nil {
		return s.collectProbe(ctx, source, admit)
	}
	identity, err := source.Identity(ctx)
	if err != nil || identity == "" {
		return makeView(source, entry{}, identityFailureStatus(err))
	}
	prior, decision := s.reserve(ctx, source, identity, admit)
	if decision != "" {
		return makeView(source, prior, decision)
	}
	if admit != nil && admit() != nil {
		return makeView(source, prior, retainedStatus(prior))
	}
	accounts, readErr := source.Read(ctx)
	check, stop := context.WithTimeout(s.ctx, time.Second)
	defer stop()
	current, err := source.Identity(check)
	if err != nil || current != identity || !accountsBoundTo(identity, accounts) {
		return makeView(source, entry{}, identityFailureStatus(err))
	}
	return s.settle(s.ctx, source, prior, accounts, readErr)
}

func accountsBoundTo(identity string, accounts []protocol.UsageAccount) bool {
	for _, account := range accounts {
		if account.ID != identity {
			return false
		}
	}
	return true
}

func identityFailureStatus(err error) string {
	if errors.Is(err, ErrNeedsLogin) {
		return resultNeedsLogin
	}
	return resultUnavailable
}

func (s *Store) reserve(ctx context.Context, source Source, identity string, admit func() error) (entry, string) {
	s.mu.Lock()
	prior := s.cache[source.ID]
	s.mu.Unlock()
	if prior.Identity != identity {
		prior.Identity, prior.Accounts, prior.Status = identity, nil, resultUnavailable
	}
	now := s.now().UTC()
	if prior.RetryAt != nil && now.Before(*prior.RetryAt) {
		return prior, prior.Status
	}
	if ctx.Err() != nil || admit != nil && admit() != nil {
		return prior, retainedStatus(prior)
	}
	next := prior
	nextAt := now.Add(minInterval)
	next.Attempt, next.RetryAt = &now, &nextAt
	next.Status = retainedStatus(prior)
	if err := s.commit(ctx, source.ID, next, admit); err != nil {
		if errors.Is(err, errAdmissionChanged) {
			return prior, retainedStatus(prior)
		}
		return prior, "cache-error"
	}
	return next, ""
}

func retainedStatus(prior entry) string {
	if len(prior.Accounts) != 0 {
		return "retained"
	}
	return resultUnavailable
}

func (s *Store) settle(ctx context.Context, source Source, prior entry, accounts []protocol.UsageAccount, readErr error) sourceView {
	next := prior
	if readErr == nil && validAccounts(accounts) {
		next.Accounts, next.Status = accounts, resultAvailable
	} else {
		nextAt := prior.Attempt.Add(failureInterval)
		next.RetryAt = &nextAt
		if errors.Is(readErr, ErrNeedsLogin) {
			next.Status = resultNeedsLogin
		}
	}
	if err := s.commit(ctx, source.ID, next, nil); err != nil {
		return makeView(source, prior, "cache-error")
	}
	return makeView(source, next, next.Status)
}

// commit serializes writers without blocking reads of published state.
func (s *Store) commit(ctx context.Context, id string, next entry, admit func() error) error {
	select {
	case s.writeGate <- struct{}{}:
		defer func() { <-s.writeGate }()
	case <-ctx.Done():
		return fmt.Errorf("wait for usage cache writer: %w", ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("wait for usage cache writer: %w", err)
	}
	s.mu.Lock()
	entries := maps.Clone(s.cache)
	s.mu.Unlock()
	entries[id] = next
	if admit != nil && admit() != nil {
		return errAdmissionChanged
	}
	if err := s.persist(entries); err != nil {
		return err
	}
	s.mu.Lock()
	s.cache[id] = next
	s.mu.Unlock()
	return nil
}
