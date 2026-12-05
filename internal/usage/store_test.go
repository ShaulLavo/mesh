package usage

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

func testSource(read func(context.Context) ([]protocol.UsageAccount, error)) Source {
	return Source{ID: SourceCodex, Provider: "codex",
		Identity: func(context.Context) (string, error) { return "account-and-user", nil },
		Read:     read,
	}
}

func quotaAccount(label string) []protocol.UsageAccount {
	return []protocol.UsageAccount{{ID: "account-and-user", Provider: "codex", Label: label, Plan: "Pro",
		State: "ready", Source: SourceCodex, Routing: protocol.UsageRouting{Mode: "unknown"}, Windows: []protocol.UsageWindow{}}}
}

func readReport(ctx context.Context, t *testing.T, store *Store) protocol.UsageReport {
	t.Helper()
	report, err := store.Read(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := report.Validate(); err != nil {
		t.Fatal(err)
	}
	return report
}

func newMemoryStore(ctx context.Context, sources []Source, now func() time.Time) *Store {
	store := newStore(ctx, "collector", "", sources, now)
	store.persist = func(map[string]entry) error { return nil }
	return store
}

func TestUsageWarmRefreshWaitsForSettledSharedResult(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	source := testSource(func(ctx context.Context) ([]protocol.UsageAccount, error) {
		if calls.Add(1) == 1 {
			return quotaAccount("Previous"), nil
		}
		close(started)
		select {
		case <-release:
			return quotaAccount("Settled"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	store := newMemoryStore(t.Context(), []Source{source}, func() time.Time { return now })
	t.Cleanup(store.Close)
	readReport(t.Context(), t, store)
	now = now.Add(minInterval)
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { _, err := store.Read(ctx, nil); result <- err }()
	waitTestChannel(t, started)
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("reader cancellation: %v", err)
	}
	next := make(chan protocol.UsageReport, 1)
	go func() { report, _ := store.Read(t.Context(), nil); next <- report }()
	close(release)
	select {
	case report := <-next:
		if len(report.Accounts) != 1 || report.Accounts[0].Label != "Settled" {
			t.Fatalf("refresh did not show settled quota: %+v", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shared refresh did not settle")
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("want two provider attempts, got %d", n)
	}
}

func waitTestChannel(t *testing.T, channel <-chan struct{}) {
	t.Helper()
	select {
	case <-channel:
	case <-time.After(5 * time.Second):
		t.Fatal("provider attempt did not start")
	}
}

func TestUsageRechecksAccountBeforeReturningWarmRows(t *testing.T) {
	current := "account-and-user"
	source := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		return quotaAccount("Old account"), nil
	})
	source.Identity = func(context.Context) (string, error) { return current, nil }
	store := newMemoryStore(t.Context(), []Source{source}, time.Now)
	t.Cleanup(store.Close)
	report := readReport(t.Context(), t, store)
	if len(report.Accounts) != 1 {
		t.Fatalf("missing account before change: %+v", report)
	}
	current = "new-account"
	report = readReport(t.Context(), t, store)
	if len(report.Accounts) != 0 || report.Sources[0].Status != "unavailable" {
		t.Fatalf("new login inherited previous quota: %+v", report)
	}
}

func TestUsageCrashPreservesAdmissionFloor(t *testing.T) {
	file := filepath.Join(t.TempDir(), "usage.json")
	run, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(run, executable, "-test.run=^TestUsageCrashChild$") //nolint:gosec // re-exec the fixture test
	cmd.Env = append(os.Environ(), "MESH_TEST_USAGE_CRASH="+file)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewScanner(stdout)
	started := reader.Scan() && reader.Text() == "provider called"
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if !started {
		t.Fatal("fixture did not reach provider before abrupt exit")
	}
	source := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		t.Error("restart issued a duplicate request during the persisted interval")
		return quotaAccount("Duplicate"), nil
	})
	store := newStore(t.Context(), "collector", file, []Source{source}, time.Now)
	t.Cleanup(store.Close)
	report := readReport(t.Context(), t, store)
	result := report.Sources[0]
	if result.AttemptedAt == nil || result.NextAttemptAt == nil || result.NextAttemptAt.Sub(*result.AttemptedAt) != minInterval {
		t.Fatalf("crash lost attempt floor: %+v", result)
	}
}

func TestUsageCrashChild(t *testing.T) {
	file := os.Getenv("MESH_TEST_USAGE_CRASH")
	if file == "" {
		t.Skip("crash fixture runs in a subprocess")
	}
	source := testSource(func(ctx context.Context) ([]protocol.UsageAccount, error) {
		fmt.Println("provider called")
		<-ctx.Done()
		return nil, ctx.Err()
	})
	store := newStore(t.Context(), "collector", file, []Source{source}, time.Now)
	t.Cleanup(store.Close)
	readReport(t.Context(), t, store)
	t.Fatal("fixture was not killed")
}

func TestUsageDiscardsObservationFromInterveningLogin(t *testing.T) {
	source := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		rows := quotaAccount("Intervening login")
		rows[0].ID = "account-b"
		return rows, nil
	})
	path := filepath.Join(t.TempDir(), "usage.json")
	store := newStore(t.Context(), "collector", path, []Source{source}, time.Now)
	t.Cleanup(store.Close)
	result := readReport(t.Context(), t, store)
	if len(result.Accounts) != 0 || result.Sources[0].Status != resultUnavailable {
		t.Fatalf("a B observation reached an A report: %+v", result)
	}
	reopened := newStore(t.Context(), "collector", path, []Source{source}, time.Now)
	t.Cleanup(reopened.Close)
	result = readReport(t.Context(), t, reopened)
	if len(result.Accounts) != 0 || result.Sources[0].AttemptedAt == nil {
		t.Fatalf("disagreeing quota was persisted or its attempt floor was lost: %+v", result)
	}
}

func TestUsageProviderFailureKeepsHealthySource(t *testing.T) {
	failed := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		return nil, ErrNeedsLogin
	})
	healthy := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		rows := quotaAccount("Claude account")
		rows[0].Source, rows[0].Provider = SourceClaude, "claude"
		return rows, nil
	})
	healthy.ID, healthy.Provider = SourceClaude, "claude"
	store := newMemoryStore(t.Context(), []Source{healthy, failed}, time.Now)
	t.Cleanup(store.Close)
	result := readReport(t.Context(), t, store)
	if len(result.Accounts) != 1 || result.Accounts[0].Provider != "claude" || result.Sources[1].Status != resultNeedsLogin {
		t.Fatalf("failure obscured the healthy reading: %+v", result)
	}
}

func TestUsageRechecksAdmissionAfterWaitingForSourceIdentity(t *testing.T) {
	var revoked atomic.Bool
	source := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		t.Error("revoked reader triggered a quota request")
		return nil, nil
	})
	source.Identity = func(context.Context) (string, error) {
		revoked.Store(true)
		return "account-and-user", nil
	}
	store := newMemoryStore(t.Context(), []Source{source}, time.Now)
	t.Cleanup(store.Close)
	report, err := store.Read(t.Context(), func() error {
		if revoked.Load() {
			return errors.New("revoked")
		}
		return nil
	})
	if err != nil || report.Sources[0].AttemptedAt != nil {
		t.Fatalf("revocation reserved an attempt: %+v %v", report, err)
	}
}

func TestUsageReportDeadlineDoesNotWaitForCacheIO(t *testing.T) {
	now := time.Now().UTC()
	next := now.Add(minInterval)
	rows := quotaAccount("Settled Claude")
	rows[0].Provider, rows[0].Source = "claude", SourceClaude

	fresh := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		return quotaAccount("New Codex"), nil
	})
	warm := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		t.Error("warm Claude cache made a new request")
		return nil, nil
	})
	warm.ID, warm.Provider = SourceClaude, "claude"
	store := newMemoryStore(t.Context(), []Source{fresh, warm}, func() time.Time { return now })
	store.cache[SourceClaude] = entry{Identity: rows[0].ID, Attempt: &now, RetryAt: &next, Status: "available", Accounts: rows}
	t.Cleanup(store.Close)
	store.waitBudget = time.Second

	blocked, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	persist := store.persist
	var writes sync.Once
	store.persist = func(entries map[string]entry) error {
		writes.Do(func() {
			close(blocked)
			<-release
		})
		return persist(entries)
	}
	reported := make(chan protocol.UsageReport, 1)
	go func() { report, _ := store.Read(t.Context(), nil); reported <- report }()
	waitTestChannel(t, blocked)
	select {
	case report := <-reported:
		if len(report.Accounts) != 1 || report.Accounts[0].Label != "Settled Claude" ||
			report.Sources[0].Status != "collecting" || report.Sources[1].Status != "available" {
			t.Fatalf("blocked writer hid healthy source: %+v", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("partial report waited for cache I/O")
	}
}

func TestUsageRevocationWhileWaitingForWriterDoesNotReserveFloor(t *testing.T) {
	source := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		t.Error("revoked request called the provider")
		return nil, nil
	})
	file := filepath.Join(t.TempDir(), "usage.json")
	store := newStore(t.Context(), "collector", file, []Source{source}, time.Now)
	t.Cleanup(store.Close)
	store.writeGate <- struct{}{}
	var revoke atomic.Bool
	admitted := make(chan struct{})
	var once sync.Once
	reported := make(chan protocol.UsageReport, 1)
	go func() {
		report, _ := store.Read(t.Context(), func() error {
			current := !revoke.Load()
			once.Do(func() { close(admitted) })
			if !current {
				return errors.New("revoked")
			}
			return nil
		})
		reported <- report
	}()
	waitTestChannel(t, admitted)
	revoke.Store(true)
	<-store.writeGate
	select {
	case report := <-reported:
		if report.Sources[0].AttemptedAt != nil || report.Sources[0].NextAttemptAt != nil {
			t.Fatalf("revoked request reserved the attempt floor: %+v", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("revoked request did not settle")
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("revoked request wrote a durable reservation: %v", err)
	}
}

func TestUsageJoinDuringSettlementRechecksLogin(t *testing.T) {
	var changed atomic.Bool
	var calls atomic.Int32
	source := testSource(func(context.Context) ([]protocol.UsageAccount, error) {
		calls.Add(1)
		return quotaAccount("Old login"), nil
	})
	source.Identity = func(context.Context) (string, error) {
		if changed.Load() {
			return "replacement-login", nil
		}
		return "account-and-user", nil
	}
	store := newMemoryStore(t.Context(), []Source{source}, time.Now)
	t.Cleanup(store.Close)
	publish, release := make(chan struct{}), make(chan struct{})
	settled := sync.OnceFunc(func() { close(release) })
	defer settled()
	persist := store.persist
	store.persist = func(entries map[string]entry) error {
		if len(entries[SourceCodex].Accounts) != 0 {
			close(publish)
			<-release
		}
		return persist(entries)
	}
	first := store.start(source, nil)
	waitTestChannel(t, publish)
	changed.Store(true)
	second := store.start(source, nil)
	if second != first {
		t.Fatal("the later reader did not join the settling job")
	}
	settled()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	view := readSourceView(ctx, source, second)
	if len(view.accounts) != 0 || view.source.Status != resultUnavailable || calls.Load() != 1 {
		t.Fatalf("reader received old-account quota or refetched: %+v", view)
	}
}

func TestUsageCollectingReportKeepsCommittedAttemptTimes(t *testing.T) {
	now := time.Now().UTC()
	started, release := make(chan struct{}), make(chan struct{})
	source := testSource(func(ctx context.Context) ([]protocol.UsageAccount, error) {
		close(started)
		select {
		case <-release:
			return quotaAccount("Settled"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	store := newMemoryStore(t.Context(), []Source{source}, func() time.Time { return now })
	t.Cleanup(store.Close)
	defer close(release)
	store.waitBudget = time.Second
	results := make(chan protocol.UsageReport, 1)
	go func() { report, _ := store.Read(t.Context(), nil); results <- report }()
	waitTestChannel(t, started)
	select {
	case report := <-results:
		got := report.Sources[0]
		if len(report.Accounts) != 0 || got.Status != "collecting" ||
			got.AttemptedAt == nil || !got.AttemptedAt.Equal(now) ||
			got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(now.Add(minInterval)) {
			t.Fatalf("partial report lost attempt times or returned unsettled readings: %+v", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("collecting report did not return")
	}
}
