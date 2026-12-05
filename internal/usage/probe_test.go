package usage

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

func testProbeSource(read func(context.Context, func(launchIdentity) error) ([]protocol.UsageAccount, error)) Source {
	return Source{ID: SourceAntigravity, Provider: "antigravity",
		Identity:    func(context.Context) (string, error) { return SourceAntigravity, nil },
		GuardedRead: read}
}

func testProbeQuota() []protocol.UsageAccount {
	return []protocol.UsageAccount{{ID: SourceAntigravity, Provider: "antigravity",
		Label: "Local account", Plan: "Unknown", State: "ready", Source: SourceAntigravity,
		Routing: protocol.UsageRouting{Mode: "single"}, Windows: []protocol.UsageWindow{}}}
}

func setProbeTestBoot(store *Store, bootID string) {
	store.bootID = bootID
	store.bootElapsed = func() (time.Duration, error) { return time.Hour, nil }
}

func TestAntigravityFloorUsesLaunchTimeAfterDelayedWrite(t *testing.T) {
	start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(start.UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	var launches atomic.Int32
	source := testProbeSource(func(_ context.Context, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
		launches.Add(1)
		if err := record(launchIdentity{PID: 100, StartTicks: 10, StartedAt: now()}); err != nil {
			return nil, err
		}
		return testProbeQuota(), nil
	})
	store := newMemoryStore(t.Context(), []Source{source}, now)
	t.Cleanup(store.Close)
	store.bootID = "boot-a"
	store.bootElapsed = func() (time.Duration, error) { return time.Hour + now().Sub(start), nil }
	store.persist = func(entries map[string]entry) error {
		if marker := entries[SourceAntigravity].Probe; marker != nil && marker.PID == 0 {
			clock.Add(int64(time.Minute))
		}
		return nil
	}
	report := readReport(t.Context(), t, store)
	launch, next := start.Add(time.Minute), start.Add(time.Minute+probeInterval)
	result := report.Sources[0]
	if result.AttemptedAt == nil || !result.AttemptedAt.Equal(launch) || result.NextAttemptAt == nil || !result.NextAttemptAt.Equal(next) {
		t.Fatalf("a delayed reservation shortened the launch floor: %+v", result)
	}
	clock.Store(start.Add(probeInterval).UnixNano())
	readReport(t.Context(), t, store)
	if launches.Load() != 1 {
		t.Fatal("provider launched before five minutes since Start")
	}
}

func TestAntigravityFailedLaunchWriteKeepsDurablePause(t *testing.T) {
	file := filepath.Join(t.TempDir(), "usage-cache.json")
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	source := testProbeSource(func(_ context.Context, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
		if err := record(launchIdentity{PID: 100, StartTicks: 10, StartedAt: now}); err == nil {
			t.Error("fixture did not fail to persist launch identity")
		}
		return nil, errProbeUnsettled
	})
	store := newStore(t.Context(), "collector", file, []Source{source}, func() time.Time { return now })
	t.Cleanup(store.Close)
	setProbeTestBoot(store, "boot-a")
	persist := store.persist
	var rejectedWrites atomic.Int32
	store.persist = func(entries map[string]entry) error {
		if marker := entries[SourceAntigravity].Probe; marker != nil && marker.PID != 0 {
			rejectedWrites.Add(1)
			return errors.New("fixture stopped storing launch identity")
		}
		return persist(entries)
	}
	report := readReport(t.Context(), t, store)
	if len(report.Accounts) != 0 || report.Sources[0].Status != resultPaused || report.Sources[0].AttemptedAt != nil || rejectedWrites.Load() != 1 {
		t.Fatalf("uncommitted launch produced quota: %+v", report)
	}
	now = now.Add(time.Hour)
	reloaded := newStore(t.Context(), "collector", file, []Source{source}, func() time.Time { return now })
	t.Cleanup(reloaded.Close)
	setProbeTestBoot(reloaded, "boot-a")
	if err := reloaded.RearmAntigravity(t.Context()); err == nil {
		t.Fatal("same-boot rearm accepted a missing prior process identity")
	}
	if report := readReport(t.Context(), t, reloaded); report.Sources[0].Status != resultPaused {
		t.Fatalf("restart lost unresolved launch: %+v", report)
	}
	setProbeTestBoot(reloaded, "boot-b")
	if err := reloaded.RearmAntigravity(t.Context()); err != nil {
		t.Fatal(err)
	}
	report = readReport(t.Context(), t, reloaded)
	result := report.Sources[0]
	if result.AttemptedAt != nil || result.NextAttemptAt == nil || !result.NextAttemptAt.Equal(now.Add(probeInterval)) {
		t.Fatalf("reboot rearm lost the conservative floor: %+v", result)
	}
}

func TestAntigravityAuthLatchSurvivesReadsAndRearmKeepsFloor(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	var launches atomic.Int32
	source := testProbeSource(func(_ context.Context, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
		launches.Add(1)
		if err := record(launchIdentity{PID: 100, StartTicks: 10, StartedAt: now}); err != nil {
			return nil, err
		}
		return nil, ErrNeedsLogin
	})
	store := newMemoryStore(t.Context(), []Source{source}, func() time.Time { return now })
	t.Cleanup(store.Close)
	setProbeTestBoot(store, "boot-a")
	account := testProbeQuota()
	observed := now.Add(-time.Minute)
	used := 30.0
	account[0].Windows = []protocol.UsageWindow{{ID: "gemini-weekly", Label: "Gemini weekly", Source: SourceAntigravity,
		LastSeenAt: &observed, UsedPercent: &used, Status: "allowed"}}
	store.cache[SourceAntigravity] = entry{Identity: SourceAntigravity, Accounts: account, Status: "available"}
	for range 2 {
		report := readReport(t.Context(), t, store)
		if report.Sources[0].Status != resultNeedsLogin || len(report.Accounts) != 1 || !report.Accounts[0].Windows[0].Stale {
			t.Fatalf("auth stop did not mark old windows historical: %+v", report)
		}
	}
	if err := store.RearmAntigravity(t.Context()); err != nil {
		t.Fatal(err)
	}
	report := readReport(t.Context(), t, store)
	if launches.Load() != 1 || report.Sources[0].NextAttemptAt == nil || !report.Sources[0].NextAttemptAt.Equal(now.Add(probeInterval)) ||
		len(report.Accounts) != 1 || !report.Accounts[0].Windows[0].Stale {
		t.Fatalf("rearm restarted the probe or changed its floor: %+v", report)
	}
}

func TestAntigravityAuthEvidenceSurvivesWritesFailingAfterStart(t *testing.T) {
	for _, failure := range []string{"launch", "settlement"} {
		t.Run(failure, func(t *testing.T) { assertKnownAuthAfterCacheFailure(t, failure) })
	}
}

func assertKnownAuthAfterCacheFailure(t *testing.T, failure string) {
	t.Helper()
	var launches atomic.Int32
	source := testProbeSource(func(_ context.Context, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
		launches.Add(1)
		if err := record(launchIdentity{PID: 100, StartTicks: 10, StartedAt: time.Now()}); err != nil {
			return nil, errors.Join(errProbeUnsettled, ErrNeedsLogin)
		}
		return nil, ErrNeedsLogin
	})
	store := newMemoryStore(t.Context(), []Source{source}, time.Now)
	t.Cleanup(store.Close)
	setProbeTestBoot(store, "boot-a")
	var saved entry
	var launchWrites, stopWrites atomic.Int32
	store.persist = func(entries map[string]entry) error {
		entry := entries[SourceAntigravity]
		if entry.Probe.PID != 0 && entry.Probe.State == probeUnsettled {
			launchWrites.Add(1)
		}
		if entry.Probe.State == resultNeedsLogin {
			stopWrites.Add(1)
		}
		switch {
		case failure == "launch" && entry.Probe.PID != 0 && entry.Probe.State == probeUnsettled:
			return errors.New("fixture launch record rejected")
		case failure == "settlement" && entry.Probe.State == resultNeedsLogin:
			return errors.New("fixture stop write rejected")
		}
		saved = entry
		return nil
	}
	for range 2 {
		report := readReport(t.Context(), t, store)
		if report.Sources[0].Status != resultNeedsLogin || len(report.Accounts) != 0 {
			t.Fatalf("writer failure erased known auth evidence: %+v", report)
		}
	}
	if launches.Load() != 1 || launchWrites.Load() != 1 || stopWrites.Load() != 1 {
		t.Fatalf("fixture missed the failing write or relaunched: launches=%d launchWrites=%d stopWrites=%d",
			launches.Load(), launchWrites.Load(), stopWrites.Load())
	}
	want := resultNeedsLogin
	if failure == "settlement" {
		want = probeUnsettled
	}
	if saved.Probe == nil || saved.Probe.State != want {
		t.Fatalf("durable auth safety was lost: %+v", saved)
	}
}

func TestAntigravitySameBootRestartIgnoresForwardWallStep(t *testing.T) {
	file := filepath.Join(t.TempDir(), "usage-cache.json")
	wall := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	elapsed := time.Hour
	now := func() time.Time { return wall }
	var launches atomic.Int32
	source := testProbeSource(func(_ context.Context, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
		launches.Add(1)
		if err := record(launchIdentity{PID: 100, StartTicks: 10, StartedAt: now()}); err != nil {
			return nil, err
		}
		return testProbeQuota(), nil
	})
	open := func() *Store {
		store := newStore(t.Context(), "collector", file, []Source{source}, now)
		t.Cleanup(store.Close)
		store.bootID = "boot-a"
		store.bootElapsed = func() (time.Duration, error) { return elapsed, nil }
		return store
	}
	store := open()
	readReport(t.Context(), t, store)
	store.Close()
	wall = wall.Add(time.Hour)
	reopened := open()
	report := readReport(t.Context(), t, reopened)
	next := report.Sources[0].NextAttemptAt
	if launches.Load() != 1 || next == nil || !next.Equal(wall.Add(probeInterval)) {
		t.Fatalf("forward clock step bypassed or misreported durable floor: %+v", report)
	}
	elapsed += probeInterval
	readReport(t.Context(), t, reopened)
	if launches.Load() != 2 {
		t.Fatal("elapsed boot clock did not clear the floor")
	}
}
