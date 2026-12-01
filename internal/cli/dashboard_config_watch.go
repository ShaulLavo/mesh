package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/usagefeed"
)

const (
	dashboardFeedDisabled = "disabled"
	dashboardFeedEnabled  = "enabled"
	dashboardFeedInvalid  = "invalid"
)

type dashboardFeedRunner interface {
	Run(context.Context, func(usagefeed.Result)) error
}
type dashboardFeedResult struct {
	generation uint64
	result     usagefeed.Result
}
type dashboardFeedWatcher struct {
	read     func() (dashboardFeedValue, error)
	fetcher  func(string) (dashboardFeedRunner, error)
	interval time.Duration
}

func newDashboardFeedWatcher() *dashboardFeedWatcher {
	return &dashboardFeedWatcher{read: readDashboardFeed, fetcher: func(url string) (dashboardFeedRunner, error) {
		return usagefeed.New(usagefeed.Config{URL: url})
	}, interval: time.Second}
}

func readDashboardFeed() (dashboardFeedValue, error) {
	path, err := ConfigPath()
	if err != nil {
		return dashboardFeedValue{}, err
	}
	dir, err := openClientConfigDirectory(filepath.Dir(path), false)
	if err != nil || dir == nil {
		return dashboardFeedValue{}, err
	}
	defer func() { _ = dir.Close() }()
	contents, err := readClientConfig(dir)
	if errors.Is(err, os.ErrNotExist) {
		return dashboardFeedValue{}, nil
	}
	if err != nil {
		return dashboardFeedValue{}, err
	}
	return validatedFeedConfig(contents, path)
}

type dashboardFeedSession struct {
	watcher *dashboardFeedWatcher
	publish func(DashboardUsageUpdate)
	results chan dashboardFeedResult
	stop    context.CancelFunc
	done    chan struct{}
	current DashboardUsageUpdate
}

func (w *dashboardFeedWatcher) Run(ctx context.Context, publish func(DashboardUsageUpdate)) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("dashboard configuration watch: %w", err)
	}
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	session := dashboardFeedSession{watcher: w, publish: publish, results: make(chan dashboardFeedResult, 1)}
	defer func() { stopDashboardFeed(session.stop, session.done) }()
	if err := session.refresh(ctx); err != nil {
		return err
	}
	for {
		if err := session.step(ctx, ticker.C); err != nil {
			return err
		}
	}
}
func (s *dashboardFeedSession) step(ctx context.Context, ticks <-chan time.Time) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("dashboard configuration watch: %w", ctx.Err())
	case <-ticks:
		return s.refresh(ctx)
	case next := <-s.results:
		s.receive(next)
	}
	return nil
}

func (s *dashboardFeedSession) refresh(ctx context.Context) error {
	next := s.watcher.configuration()
	if s.current.Generation != 0 && next.Digest == s.current.Digest && next.State == s.current.State {
		return nil
	}
	stopDashboardFeed(s.stop, s.done)
	s.stop, s.done = nil, nil
	next.Generation = s.current.Generation + 1
	s.current = next
	s.publish(s.current)
	if !s.current.Enabled {
		return nil
	}
	fetcher, err := s.watcher.fetcher(next.URL)
	if err != nil {
		return fmt.Errorf("dashboard feed setup: %w", err)
	}
	run, stop := context.WithCancel(ctx)
	s.stop, s.done = stop, make(chan struct{})
	go runDashboardFeed(run, fetcher, s.current.Generation, s.results, s.done)
	return nil
}
func (s *dashboardFeedSession) receive(next dashboardFeedResult) {
	if next.generation != s.current.Generation {
		return
	}
	s.current.Result = next.result
	s.publish(s.current)
}
func stopDashboardFeed(stop context.CancelFunc, done chan struct{}) {
	if stop == nil {
		return
	}
	stop()
	<-done
}
func runDashboardFeed(ctx context.Context, fetcher dashboardFeedRunner, generation uint64, results chan<- dashboardFeedResult, done chan struct{}) {
	defer close(done)
	_ = fetcher.Run(ctx, func(result usagefeed.Result) {
		next := dashboardFeedResult{generation, result}
		select {
		case results <- next:
		case <-ctx.Done():
		}
	})
}
func (w *dashboardFeedWatcher) configuration() DashboardUsageUpdate {
	value, err := w.read()
	state := dashboardFeedDisabled
	if value.URL != "" {
		state = dashboardFeedEnabled
	}
	result := DashboardUsageUpdate{State: state, Enabled: state == dashboardFeedEnabled, Digest: value.Digest(), URL: value.URL}
	if err != nil {
		result.State, result.Enabled, result.URL, result.Digest = dashboardFeedInvalid, false, "", (dashboardFeedValue{}).Digest()
		result.Result = usagefeed.Result{Failing: true, Err: err}
	}
	return result
}
