package usage

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/oneshot"
	"github.com/shaul/mesh/internal/protocol"
	"golang.org/x/sys/unix"
)

func TestAntigravitySameBootCannotRearmWhileProbeIsLive(t *testing.T) {
	pid := os.Getpid()
	ticks, err := antigravityProcessTicks(pid)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	attempt := now.Add(-time.Hour)
	retryAt := attempt.Add(probeInterval)
	source := probeNoLaunch(t)
	store := newMemoryStore(t.Context(), []Source{source}, func() time.Time { return now })
	t.Cleanup(store.Close)
	store.bootID = "fixture-boot"
	store.bootElapsed = func() (time.Duration, error) { return 2 * time.Hour, nil }
	store.cache[SourceAntigravity] = entry{Identity: SourceAntigravity, Attempt: &attempt, RetryAt: &retryAt,
		Status: resultUnavailable, Floor: &probeFloor{BootID: store.bootID, Until: time.Hour},
		Probe: &probeMarker{State: probeUnsettled, BootID: store.bootID, PID: pid, StartTicks: ticks}}
	if err := store.RearmAntigravity(t.Context()); err == nil {
		t.Fatal("rearm accepted the known-live old process with an expired floor")
	}
	report := readReport(t.Context(), t, store)
	if report.Sources[0].Status != resultPaused {
		t.Fatalf("live process did not keep collection paused: %+v", report)
	}
}

func TestAntigravityHardCrashBetweenStartAndSettlement(t *testing.T) {
	for _, point := range []string{"before-record", "after-record"} {
		t.Run(point, func(t *testing.T) { antigravityCrashFixture(t, point) })
	}
}

func antigravityCrashFixture(t *testing.T, point string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "old-probe")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nwhile :; do :; done\n"), 0o700); err != nil { //nolint:gosec // private executable fixture in the test directory
		t.Fatal(err)
	}
	file := filepath.Join(dir, "usage-cache.json")
	cmd, pid, ticks := startCrashFixture(t, file, path, point)
	assertLiveThenExit(t, cmd, pid, ticks)

	now := time.Now().UTC().Add(time.Hour)
	launches := 0
	source := testProbeSource(func(_ context.Context, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
		launches++
		if err := record(launchIdentity{PID: 100, StartTicks: 10, StartedAt: now}); err != nil {
			return nil, err
		}
		return testProbeQuota(), nil
	})
	store := newStore(t.Context(), "collector", file, []Source{source}, func() time.Time { return now })
	t.Cleanup(store.Close)
	store.bootID = "fixture-boot"
	if floor := store.cache[SourceAntigravity].Floor; floor != nil {
		store.bootElapsed = func() (time.Duration, error) { return floor.Until + time.Hour, nil }
	}
	report := readReport(t.Context(), t, store)
	if report.Sources[0].Status != resultPaused {
		t.Fatalf("daemon crash lost the durable pause: %+v", report)
	}
	if point == "before-record" {
		if err := store.RearmAntigravity(t.Context()); err == nil {
			t.Fatal("rearm accepted an unknown same-boot process")
		}
		readReport(t.Context(), t, store)
		if launches != 0 {
			t.Fatal("unknown process did not keep collection stopped")
		}
		return
	}
	if err := store.RearmAntigravity(t.Context()); err != nil {
		t.Fatalf("proof of process exit did not allow rearm: %v", err)
	}
	report = readReport(t.Context(), t, store)
	if launches != 1 || report.Sources[0].Status != "available" {
		t.Fatalf("demand after proven exit and rearm did not settle: %+v", report)
	}
}

func startCrashFixture(t *testing.T, file, path, point string) (*exec.Cmd, int, uint64) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestAntigravityCrashChild$") //nolint:gosec // re-exec the test fixture
	cmd.Env = append(os.Environ(), "MESH_TEST_AGY_CACHE="+file, "MESH_TEST_AGY_PATH="+path, "MESH_TEST_AGY_POINT="+point)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	lines := bufio.NewScanner(out)
	var pid int
	var ticks uint64
	if !lines.Scan() {
		t.Fatal("crash fixture did not reach its launch record")
	}
	if _, err := fmt.Sscanf(lines.Text(), "%d %d", &pid, &ticks); err != nil || pid <= 0 || ticks == 0 {
		t.Fatal("crash fixture returned an invalid process identity")
	}
	return cmd, pid, ticks
}

func assertLiveThenExit(t *testing.T, parent *exec.Cmd, pid int, ticks uint64) {
	t.Helper()
	if gone, err := antigravityProcessGone(pid, ticks); err != nil || gone {
		t.Fatalf("probe was not running at the crash fence: %v", err)
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = parent.Wait()
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} //nolint:gosec // Linux file descriptors fit in int32.
	if n, err := unix.Poll(fds, 5000); err != nil || n != 1 || fds[0].Revents&unix.POLLIN == 0 {
		t.Fatalf("old probe remained active after daemon hard exit: %v", err)
	}
}

func probeNoLaunch(t *testing.T) Source {
	t.Helper()
	return testProbeSource(func(context.Context, func(launchIdentity) error) ([]protocol.UsageAccount, error) {
		t.Error("paused Antigravity source launched")
		return nil, errors.New("unexpected launch")
	})
}

func TestAntigravityCrashChild(t *testing.T) {
	file := os.Getenv("MESH_TEST_AGY_CACHE")
	if file == "" {
		t.Skip("crash fixture runs in a subprocess")
	}
	source := testProbeSource(crashSource(os.Getenv("MESH_TEST_AGY_PATH")))
	store := newStore(t.Context(), "collector", file, []Source{source}, time.Now)
	t.Cleanup(store.Close)
	store.bootID = "fixture-boot"
	wrapCrashRecord(store, os.Getenv("MESH_TEST_AGY_POINT"))
	_, _ = store.Read(t.Context(), nil)
	t.Fatal("crash fixture was not killed")
}

func crashSource(path string) func(context.Context, func(launchIdentity) error) ([]protocol.UsageAccount, error) {
	return func(_ context.Context, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
		run, err := oneshot.Start(oneshot.Spec{Path: path, Args: []string{path}, OutputBytes: 100,
			Timeout: 20 * time.Second, ParentDeath: true})
		if err != nil {
			return nil, fmt.Errorf("start crash fixture: %w", err)
		}
		ticks, err := antigravityProcessTicks(run.PID())
		if err != nil {
			run.StopNow()
			<-run.Done()
			return nil, err
		}
		err = record(launchIdentity{PID: run.PID(), StartTicks: ticks, StartedAt: run.StartedAt()})
		run.StopNow()
		<-run.Done()
		return nil, err
	}
}

func wrapCrashRecord(store *Store, point string) {
	persist := store.persist
	store.persist = func(entries map[string]entry) error {
		marker := entries[SourceAntigravity].Probe
		if marker == nil || marker.PID == 0 {
			return persist(entries)
		}
		if point == "after-record" {
			if err := persist(entries); err != nil {
				return err
			}
		}
		fmt.Printf("%d %d\n", marker.PID, marker.StartTicks)
		// The parent kills this process at the chosen persistence boundary.
		select {}
	}
}
