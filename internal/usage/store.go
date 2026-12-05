// Package usage owns the daemon quota cache and its demand-driven readers.
package usage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

const (
	SourceClaude = "claude-local"
	SourceCodex  = "codex-native"
	SourceProxy  = "codex-proxy"

	resultUnavailable = "unavailable"
	resultNeedsLogin  = "needs-login"

	minInterval     = 3 * time.Minute
	failureInterval = 5 * time.Minute
	collectTimeout  = 6 * time.Second
	waitTimeout     = 6500 * time.Millisecond
)

var ErrNeedsLogin = errors.New("usage source needs login")

// Source reads quota and checks its account binding without using a quota endpoint for identity.
type Source struct {
	ID       string
	Provider string
	Identity func(context.Context) (string, error)
	Read     func(context.Context) ([]protocol.UsageAccount, error)
}

type entry struct {
	Identity string                  `json:"identity"`
	Attempt  *time.Time              `json:"attempt"`
	RetryAt  *time.Time              `json:"retryAt"`
	Status   string                  `json:"status"`
	Accounts []protocol.UsageAccount `json:"accounts"`
}

type sourceView struct {
	source   protocol.UsageSource
	accounts []protocol.UsageAccount
}

type job struct {
	done chan struct{}
	view sourceView
}

// Store has one writer, the daemon holding daemon.lock.
type Store struct {
	ctx       context.Context
	cancel    context.CancelFunc
	id        string
	now       func() time.Time
	file      string
	sources   []Source
	mu        sync.Mutex
	closed    bool
	cache     map[string]entry
	jobs      map[string]*job
	loadError error
	workers   sync.WaitGroup
}

func newStore(ctx context.Context, id, file string, sources []Source, now func() time.Time) *Store {
	lifetime, cancel := context.WithCancel(ctx)
	cache, err := loadCache(file)
	return &Store{ctx: lifetime, cancel: cancel, id: id, now: now, file: file,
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
	wait, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()
	jobs := make([]*job, 0, len(s.sources))
	for _, source := range s.sources {
		jobs = append(jobs, s.start(source, admit)) //nolint:contextcheck // Shared work uses the daemon lifetime, not the requesting viewer.
	}
	for _, pending := range jobs {
		select {
		case <-pending.done:
		case <-wait.Done():
		}
	}
	if err := ctx.Err(); err != nil {
		return protocol.UsageReport{}, fmt.Errorf("wait for usage: %w", err)
	}
	return s.report(jobs), nil
}

func (s *Store) report(jobs []*job) protocol.UsageReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	report := protocol.UsageReport{SchemaVersion: 1, CollectorID: s.id, GeneratedAt: s.now().UTC(),
		Sources: make([]protocol.UsageSource, 0, len(jobs)), Accounts: []protocol.UsageAccount{}}
	seen := make(map[string]bool)
	for _, pending := range jobs {
		report.Sources = append(report.Sources, pending.view.source)
		report.Accounts = appendAccounts(report.Accounts, pending.view.accounts, seen)
	}
	return report
}

func appendAccounts(target, accounts []protocol.UsageAccount, seen map[string]bool) []protocol.UsageAccount {
	for _, account := range accounts {
		if seen[account.ID] {
			continue
		}
		seen[account.ID] = true
		target = append(target, account)
	}
	return target
}

func (s *Store) start(source Source, admit func() error) *job {
	s.mu.Lock()
	defer s.mu.Unlock()
	if running := s.jobs[source.ID]; running != nil {
		return running
	}
	pending := &job{done: make(chan struct{}), view: makeView(source, entry{}, "collecting")}
	if s.closed || s.ctx.Err() != nil || s.loadError != nil {
		pending.view = makeView(source, entry{}, "cache-error")
		close(pending.done)
		return pending
	}
	s.jobs[source.ID] = pending
	s.workers.Go(func() {
		view := s.collect(source, pending, admit)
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
		source: protocol.UsageSource{ID: source.ID, Provider: source.Provider, Status: status,
			AttemptedAt: cached.Attempt, NextAttemptAt: cached.RetryAt},
		accounts: cached.Accounts,
	}
}

func (s *Store) collect(source Source, pending *job, admit func() error) sourceView {
	ctx, cancel := context.WithTimeout(s.ctx, collectTimeout)
	defer cancel()
	identity, err := source.Identity(ctx)
	if err != nil || identity == "" {
		return identityFailure(source, err)
	}
	prior, decision := s.reserve(ctx, source, identity, pending, admit)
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
	if err != nil || current != identity || !accountsBoundTo(source, identity, accounts) {
		return identityFailure(source, err)
	}
	return s.settle(source, prior, accounts, readErr)
}

func accountsBoundTo(source Source, identity string, accounts []protocol.UsageAccount) bool {
	if source.ID == SourceProxy {
		return true
	}
	for _, account := range accounts {
		if account.ID != identity {
			return false
		}
	}
	return true
}

func identityFailure(source Source, err error) sourceView {
	status := resultUnavailable
	if errors.Is(err, ErrNeedsLogin) {
		status = resultNeedsLogin
	}
	return makeView(source, entry{}, status)
}

func (s *Store) reserve(ctx context.Context, source Source, identity string, pending *job, admit func() error) (entry, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prior := s.cache[source.ID]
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
	if err := s.commit(source.ID, next); err != nil {
		return prior, "cache-error"
	}
	pending.view = makeView(source, entry{Attempt: next.Attempt, RetryAt: next.RetryAt}, "collecting")
	return next, ""
}

func retainedStatus(prior entry) string {
	if len(prior.Accounts) != 0 {
		return "retained"
	}
	return resultUnavailable
}

func (s *Store) settle(source Source, prior entry, accounts []protocol.UsageAccount, readErr error) sourceView {
	next := prior
	if readErr == nil && validAccounts(accounts) {
		next.Accounts, next.Status = accounts, "available"
	} else {
		nextAt := prior.Attempt.Add(failureInterval)
		next.RetryAt = &nextAt
		if errors.Is(readErr, ErrNeedsLogin) {
			next.Status = resultNeedsLogin
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.commit(source.ID, next); err != nil {
		return makeView(source, prior, "cache-error")
	}
	return makeView(source, next, next.Status)
}

// commit runs under mu. Uncommitted results cannot become the visible cache.
func (s *Store) commit(id string, next entry) error {
	prior, known := s.cache[id]
	s.cache[id] = next
	if err := writeCache(s.file, s.cache); err != nil {
		if known {
			s.cache[id] = prior
		} else {
			delete(s.cache, id)
		}
		return err
	}
	return nil
}
