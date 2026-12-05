package usage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

const (
	probeInterval  = 5 * time.Minute
	probeUnsettled = "unsettled"
	resultPaused   = "paused"
)

var errProbeUnsettled = errors.New("Antigravity probe did not commit its launch identity")

type launchIdentity struct {
	PID        int
	StartTicks uint64
	StartedAt  time.Time
}

type probeMarker struct {
	State      string `json:"state"`
	BootID     string `json:"bootId"`
	PID        int    `json:"pid,omitempty"`
	StartTicks uint64 `json:"startTicks,omitempty"`
}

func cachedView(source Source, cached entry) sourceView {
	if cached.Probe == nil {
		return makeView(source, cached, cached.Status)
	}
	status := resultPaused
	if cached.Probe.State == resultNeedsLogin {
		status = resultNeedsLogin
	}
	return makeView(source, historicalProbe(cached), status)
}

func historicalProbe(cached entry) entry {
	cached.Accounts = slices.Clone(cached.Accounts)
	for i := range cached.Accounts {
		account := &cached.Accounts[i]
		account.Windows = slices.Clone(account.Windows)
		for j := range account.Windows {
			account.Windows[j].Stale = true
		}
	}
	return cached
}

func (s *Store) collectProbe(ctx context.Context, source Source, admit func() error) sourceView {
	s.mu.Lock()
	entry := s.cache[source.ID]
	s.mu.Unlock()
	entry.Identity = source.ID
	if s.bootID == "" {
		return makeView(source, historicalProbe(entry), resultUnavailable)
	}
	marker := probeMarker{State: probeUnsettled, BootID: s.bootID}
	entry.Probe, entry.Status = &marker, retainedStatus(entry)
	if err := s.commit(ctx, source.ID, entry, admit); err != nil {
		return makeView(source, historicalProbe(entry), "cache-error")
	}
	if admit != nil && admit() != nil {
		return s.finishProbe(source, entry, nil, errAdmissionChanged)
	}
	return s.runProbe(ctx, source, entry)
}

func (s *Store) runProbe(ctx context.Context, source Source, entry entry) sourceView {
	recorded := false
	accounts, readErr := source.GuardedRead(ctx, func(launch launchIdentity) error {
		if recorded || launch.PID <= 0 || launch.StartedAt.IsZero() {
			return errProbeUnsettled
		}
		next := withLaunch(entry, launch)
		if err := s.commit(ctx, source.ID, next, nil); err != nil {
			return err
		}
		entry, recorded = next, true
		return nil
	})
	if errors.Is(readErr, errProbeUnsettled) || !recorded && readErr == nil {
		if errors.Is(readErr, ErrNeedsLogin) {
			return makeView(source, historicalProbe(entry), resultNeedsLogin)
		}
		return cachedView(source, entry)
	}
	return s.finishProbe(source, entry, accounts, readErr)
}

func withLaunch(entry entry, launch launchIdentity) entry {
	marker := *entry.Probe
	marker.PID, marker.StartTicks = launch.PID, launch.StartTicks
	entry.Probe = &marker
	started := launch.StartedAt.UTC()
	next := started.Add(probeInterval)
	if entry.RetryAt != nil && entry.RetryAt.After(next) {
		next = *entry.RetryAt
	}
	entry.Attempt, entry.RetryAt = &started, &next
	return entry
}

func (s *Store) finishProbe(source Source, entry entry, accounts []protocol.UsageAccount, readErr error) sourceView {
	next := entry
	switch {
	case errors.Is(readErr, ErrNeedsLogin):
		marker := *entry.Probe
		marker.State = resultNeedsLogin
		next.Probe, next.Status = &marker, resultNeedsLogin
	case readErr == nil && validAccounts(accounts) && accountsBoundTo(source.ID, accounts):
		next.Accounts, next.Status, next.Probe = accounts, resultAvailable, nil
	default:
		next.Probe, next.Status = nil, retainedStatus(entry)
		if !errors.Is(readErr, errAdmissionChanged) {
			next.RetryAt = probeFailureFloor(entry, s.now().UTC())
		}
	}
	if err := s.commit(s.ctx, source.ID, next, nil); err != nil {
		return cachedView(source, entry)
	}
	return cachedView(source, next)
}

func probeFailureFloor(entry entry, now time.Time) *time.Time {
	floor := now.Add(probeInterval)
	if entry.RetryAt != nil && entry.RetryAt.After(floor) {
		return entry.RetryAt
	}
	return &floor
}

// RearmAntigravity only clears a durable pause. It never starts a probe.
func (s *Store) RearmAntigravity(ctx context.Context) error {
	entry, err := s.beginRearm()
	if err != nil {
		return err
	}
	defer s.endRearm()
	if err := s.checkRearm(entry); err != nil {
		return err
	}
	if entry.Probe.PID == 0 {
		entry.RetryAt = probeFailureFloor(entry, s.now().UTC())
	}
	entry = historicalProbe(entry)
	entry.Probe, entry.Status = nil, retainedStatus(entry)
	if err := s.commit(ctx, SourceAntigravity, entry, nil); err != nil {
		return fmt.Errorf("save Antigravity rearm: %w", err)
	}
	return nil
}

func (s *Store) beginRearm() (entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil || s.loadError != nil {
		return entry{}, errors.New("usage cache unavailable")
	}
	if s.rearming || s.jobs[SourceAntigravity] != nil {
		return entry{}, errors.New("Antigravity collection is still running")
	}
	cached := s.cache[SourceAntigravity]
	if cached.Probe == nil {
		return entry{}, errors.New("Antigravity collection is not paused")
	}
	s.rearming = true
	s.workers.Add(1)
	return cached, nil
}

func (s *Store) endRearm() {
	s.mu.Lock()
	s.rearming = false
	s.mu.Unlock()
	s.workers.Done()
}

func (s *Store) checkRearm(entry entry) error {
	marker := entry.Probe
	if marker.State == resultNeedsLogin {
		return nil
	}
	if s.bootID == "" {
		return errors.New("Antigravity remains paused because the current boot could not be verified")
	}
	if marker.BootID != s.bootID {
		return nil
	}
	if marker.PID <= 0 || marker.StartTicks == 0 {
		return errors.New("Antigravity remains paused because the previous process could not be verified")
	}
	gone, err := antigravityProcessGone(marker.PID, marker.StartTicks)
	if err != nil || !gone {
		return errors.New("Antigravity remains paused until the previous process has exited")
	}
	return nil
}
