package cli

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/usagefeed"
)

type controlledDashboardFeed struct {
	name         string
	active, peak *atomic.Int32
	stopped      chan struct{}
}

func (f controlledDashboardFeed) Run(ctx context.Context, publish func(usagefeed.Result)) error {
	active := f.active.Add(1)
	defer f.active.Add(-1)
	defer close(f.stopped)
	for old := f.peak.Load(); active > old; old = f.peak.Load() {
		if f.peak.CompareAndSwap(old, active) {
			break
		}
	}
	observed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	publish(usagefeed.Result{Revision: 1, Snapshot: &usagefeed.Snapshot{GeneratedAt: observed, Accounts: []usagefeed.Account{{ID: f.name, LastSeenAt: &observed}}}})
	<-ctx.Done()
	publish(usagefeed.Result{Revision: 2, Snapshot: &usagefeed.Snapshot{Accounts: []usagefeed.Account{{ID: "late-" + f.name}}}})
	return fmt.Errorf("fixture reader stopped: %w", ctx.Err())
}
func TestDashboardFeedWatcherGenerationAndJoinedReplacement(t *testing.T) {
	var mu sync.Mutex
	value := dashboardFeedValue{}
	var readErr error
	var active, peak atomic.Int32
	w := &dashboardFeedWatcher{interval: 5 * time.Millisecond}
	w.read = func() (dashboardFeedValue, error) { mu.Lock(); defer mu.Unlock(); return value, readErr }
	w.fetcher = func(name string) (dashboardFeedRunner, error) {
		done := make(chan struct{})
		t.Cleanup(func() { assertDashboardFetcherJoined(t, done, name) })
		return controlledDashboardFeed{name, &active, &peak, done}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	events := make(chan DashboardUsageUpdate, 32)
	go func() { done <- w.Run(ctx, func(event DashboardUsageUpdate) { events <- event }) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("watcher failed to join")
		}
	})
	first := nextDashboardEvent(t, events, func(e DashboardUsageUpdate) bool { return e.State == dashboardFeedDisabled })
	if first.Generation != 1 || first.Enabled {
		t.Fatal(first)
	}
	change := func(next dashboardFeedValue, err error) { mu.Lock(); value, readErr = next, err; mu.Unlock() }
	change(dashboardFeedValue{Present: true, URL: "http://fixture/A"}, nil)
	a := nextDashboardEvent(t, events, func(e DashboardUsageUpdate) bool { return e.Result.Snapshot != nil })
	if a.Result.Revision != 1 || a.Result.Snapshot.Accounts[0].ID != "http://fixture/A" {
		t.Fatal(a)
	}
	change(dashboardFeedValue{Present: true, URL: "http://fixture/B"}, nil)
	b := nextDashboardEvent(t, events, func(e DashboardUsageUpdate) bool { return e.Generation > a.Generation && e.Result.Snapshot != nil })
	if b.Result.Revision != 1 || b.Result.Snapshot.Accounts[0].ID != "http://fixture/B" || b.Digest == a.Digest {
		t.Fatal("B revision one was lost", b)
	}
	change(dashboardFeedValue{}, errors.New("invalid fixture configuration"))
	invalid := nextDashboardEvent(t, events, func(e DashboardUsageUpdate) bool { return e.State == dashboardFeedInvalid })
	if invalid.Enabled || invalid.Result.Snapshot != nil {
		t.Fatal(invalid)
	}
	change(dashboardFeedValue{Present: true, URL: "http://fixture/B"}, nil)
	recovered := nextDashboardEvent(t, events, func(e DashboardUsageUpdate) bool {
		return e.Generation > invalid.Generation && e.Result.Snapshot != nil
	})
	if recovered.Result.Revision != 1 {
		t.Fatal(recovered)
	}
	change(dashboardFeedValue{Present: true}, nil)
	disabled := nextDashboardEvent(t, events, func(e DashboardUsageUpdate) bool {
		return e.State == dashboardFeedDisabled && e.Generation > recovered.Generation
	})
	if disabled.Result.Snapshot != nil || disabled.Enabled {
		t.Fatal(disabled)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		done <- err
	case <-time.After(time.Second):
		t.Fatal("watcher did not stop")
	}
	if peak.Load() != 1 || active.Load() != 0 {
		t.Fatalf("fetchers peak=%d active=%d", peak.Load(), active.Load())
	}
}
func nextDashboardEvent(t *testing.T, events <-chan DashboardUsageUpdate, match func(DashboardUsageUpdate) bool) DashboardUsageUpdate {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		var event DashboardUsageUpdate
		select {
		case event = <-events:
		case <-timer.C:
			t.Fatal("dashboard event missing")
			return DashboardUsageUpdate{}
		}
		if event.Result.Snapshot != nil && len(event.Result.Snapshot.Accounts) > 0 && event.Result.Snapshot.Accounts[0].ID == "late-http://fixture/A" {
			t.Fatal("late A escaped generation fence")
		}
		if match(event) {
			return event
		}
	}
}
func assertDashboardFetcherJoined(t *testing.T, done <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-done:
	default:
		t.Error("fetcher did not join", name)
	}
}

func TestDashboardUsageSetupErrorKeepsWatchingConfig(t *testing.T) {
	var value atomic.Pointer[dashboardFeedValue]
	value.Store(&dashboardFeedValue{Present: true, URL: "http://fixture/usage"})
	setupErr := errors.New("cache location unavailable")
	watcher := &dashboardFeedWatcher{
		read:     func() (dashboardFeedValue, error) { return *value.Load(), nil },
		fetcher:  func(string) (dashboardFeedRunner, error) { return nil, setupErr },
		interval: time.Millisecond,
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan DashboardUsageUpdate, 4)
	done := make(chan error, 1)
	go func() { done <- watcher.Run(ctx, func(event DashboardUsageUpdate) { events <- event }) }()
	nextDashboardEvent(t, events, func(e DashboardUsageUpdate) bool {
		return e.Enabled && errors.Is(e.Result.CacheErr, setupErr)
	})
	value.Store(&dashboardFeedValue{})
	nextDashboardEvent(t, events, func(e DashboardUsageUpdate) bool { return e.State == dashboardFeedDisabled })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("dashboard usage watcher stopped early: %v", err)
	}
}
