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

type probeFloor struct {
	BootID string        `json:"bootId"`
	Until  time.Duration `json:"untilSinceBoot"`
}

func (s *Store) cacheStatus(source Source, cached entry) (string, bool) {
	if source.ID != SourceAntigravity {
		return cached.Status, cached.RetryAt != nil && s.now().Before(*cached.RetryAt)
	}
	if cached.Probe != nil {
		if cached.Probe.State == resultNeedsLogin {
			return resultNeedsLogin, true
		}
		return resultPaused, true
	}
	if s.rearming {
		return cached.Status, true
	}
	delay, err := s.probeDelay(cached)
	if err != nil {
		return resultUnavailable, true
	}
	return cached.Status, delay > 0
}

func (s *Store) probeDelay(cached entry) (time.Duration, error) {
	elapsed, err := s.bootElapsed()
	if err != nil {
		return 0, err
	}
	if cached.Floor == nil {
		return 0, nil
	}
	if cached.Floor.BootID != s.bootID {
		return max(0, probeInterval-elapsed), nil
	}
	return max(0, cached.Floor.Until-elapsed), nil
}

func (s *Store) cachedView(source Source, cached entry, status string) sourceView {
	if source.ID == SourceAntigravity {
		cached = s.projectProbeFloor(cached)
	}
	if status == resultPaused || status == resultNeedsLogin && source.ID == SourceAntigravity {
		cached = historicalProbe(cached)
	}
	return makeView(source, cached, status)
}

func (s *Store) projectProbeFloor(cached entry) entry {
	if cached.Floor == nil {
		return cached
	}
	delay, err := s.probeDelay(cached)
	if err != nil {
		return cached
	}
	next := s.now().UTC().Add(delay)
	if cached.RetryAt != nil {
		difference := next.Sub(*cached.RetryAt)
		if difference >= -time.Second && difference <= time.Second {
			return cached
		}
	}
	cached.RetryAt = &next
	return cached
}

func (s *Store) probeView(source Source, cached entry) sourceView {
	status, _ := s.cacheStatus(source, cached)
	return s.cachedView(source, cached, status)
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
	observed := entry
	recorded := false
	accounts, readErr := source.GuardedRead(ctx, func(launch launchIdentity) error {
		if recorded || launch.PID <= 0 || launch.StartedAt.IsZero() {
			return errProbeUnsettled
		}
		next, err := s.withLaunch(entry, launch)
		if err != nil {
			return err
		}
		observed = next
		if err := s.commit(ctx, source.ID, next, nil); err != nil {
			return err
		}
		entry, recorded = next, true
		return nil
	})
	if errors.Is(readErr, ErrNeedsLogin) {
		return s.finishProbe(source, observed, nil, ErrNeedsLogin)
	}
	if errors.Is(readErr, errProbeUnsettled) || !recorded && readErr == nil {
		return s.probeView(source, entry)
	}
	return s.finishProbe(source, entry, accounts, readErr)
}

func (s *Store) withLaunch(entry entry, launch launchIdentity) (entry, error) {
	marker := *entry.Probe
	marker.PID, marker.StartTicks = launch.PID, launch.StartTicks
	entry.Probe = &marker
	started := launch.StartedAt.UTC()
	entry.Attempt = &started
	return s.extendProbeFloor(entry, started)
}

func (s *Store) extendProbeFloor(entry entry, wall time.Time) (entry, error) {
	elapsed, err := s.bootElapsed()
	if err != nil {
		return entry, err
	}
	until := elapsed + probeInterval
	if entry.Floor != nil && entry.Floor.BootID == s.bootID {
		until = max(until, entry.Floor.Until)
	}
	entry.Floor = &probeFloor{BootID: s.bootID, Until: until}
	next := wall.Add(until - elapsed)
	entry.RetryAt = &next
	return entry, nil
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
			var err error
			next, err = s.extendProbeFloor(next, s.now().UTC())
			if err != nil {
				return s.probeView(source, entry)
			}
		}
	}
	stopped := next.Status == resultNeedsLogin
	if stopped {
		// A joined process's auth stop is safe to publish even before a write.
		// The durable prelaunch marker still prevents retries after restart.
		s.mu.Lock()
		s.cache[source.ID] = next
		s.mu.Unlock()
	}
	if err := s.commit(s.ctx, source.ID, next, nil); err != nil && !stopped {
		return s.probeView(source, entry)
	}
	return s.probeView(source, next)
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
	if entry.Probe.PID == 0 || entry.Floor == nil {
		entry, err = s.extendProbeFloor(entry, s.now().UTC())
		if err != nil {
			return errors.New("Antigravity remains paused because the boot clock is unavailable")
		}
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
