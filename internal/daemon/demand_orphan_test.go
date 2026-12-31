package daemon

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/worker"
)

func ageSessionDirectory(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverySkipsAbandonedDirectoriesWithoutRemovingThem(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	for _, id := range []string{"7CMQ", "J1HM"} {
		dir := filepath.Join(l.sessionsDir, id)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ageSessionDirectory(t, dir)
	}
	logDir := filepath.Join(l.sessionsDir, "J1HM")
	if err := os.WriteFile(paths.Log(logDir), []byte("failed to start"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageSessionDirectory(t, logDir)
	if _, found, err := l.findLabelled(t.Context(), "serve /dev"); err != nil || found {
		t.Fatalf("abandoned directories blocked discovery: found=%t err=%v", found, err)
	}
	if _, err := os.Stat(paths.Log(logDir)); err != nil {
		t.Fatalf("discovery removed failed launch diagnostics: %v", err)
	}
	ref, err := worker.Reserve(l.sessionsDir, session.Managed)
	if err != nil {
		t.Fatal(err)
	}
	meta := worker.Meta{ID: ref.ID, Label: "serve /dev", State: worker.StateRunning, Reservation: &ref}
	if err := worker.WriteMeta(filepath.Join(l.sessionsDir, ref.ID), meta); err != nil {
		t.Fatal(err)
	}
	candidate, found, err := l.findLabelled(t.Context(), meta.Label)
	if err != nil || !found || candidate.ID != ref.ID {
		t.Fatalf("lost running service: %+v, %v", candidate, err)
	}
}

func requireDiscoveryBlocked(t *testing.T, l *lifecycle) {
	t.Helper()
	if _, found, err := l.findLabelled(t.Context(), "serve /dev"); err == nil || found {
		t.Fatalf("uncertain worker allowed another launch: found=%t err=%v", found, err)
	}
}

func TestDiscoveryBlocksBeforeReservationAndWithLiveSocket(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	dir := filepath.Join(l.sessionsDir, "7CMQ")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Reserve creates the directory before publishing the first marker.
	requireDiscoveryBlocked(t, l)
	listener, err := net.Listen("unix", paths.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ageSessionDirectory(t, dir)
	requireDiscoveryBlocked(t, l)
}

func TestDiscoveryBlocksDamagedAndIncompleteSessions(t *testing.T) {
	for _, path := range []func(string) string{paths.Meta, paths.Launching, paths.Owner} {
		l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
		dir := filepath.Join(l.sessionsDir, "7CMQ")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(dir), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		ageSessionDirectory(t, dir)
		requireDiscoveryBlocked(t, l)
	}
}

func TestDiscoveryBlocksUnpublishedKeyedJob(t *testing.T) {
	l := executionCatalogLifecycle(t, &lifecycleTestCatalog{})
	ref, err := worker.Reserve(l.sessionsDir, session.Execution)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(l.sessionsDir, ref.ID)
	ageSessionDirectory(t, dir)
	requireDiscoveryBlocked(t, l)
}

func TestDiscoveryBlocksReservedKeyedJob(t *testing.T) {
	l := executionCatalogLifecycle(t, &lifecycleTestCatalog{})
	// Before dispatch, the launch outcome is also not_started.
	id := reserveTerminalJob(t, l, busyJournalKey(l))
	ageSessionDirectory(t, filepath.Join(l.sessionsDir, id))
	requireDiscoveryBlocked(t, l)
}

func TestDiscoverySkipsKeyedJobThatNeverStarted(t *testing.T) {
	f := newReservationFixture(t)
	l := f.lifecycle
	l.sessionsDir = filepath.Join(l.sessionsDir, "s")
	t.Cleanup(l.closeExecution)
	l.launch = func(cfg worker.LaunchConfig) (worker.Launched, error) {
		requireDiscoveryBlocked(t, l)
		cfg.Executable = "/bin/echo"
		return l.launchDetached(cfg)
	}
	ctx := localServerContext(t.Context())
	req := busyJournalJob(filepath.Join(filepath.Dir(l.sessionsDir), "missing"))
	req.RequestKey, req.RequestID = "missing-cwd", "create"
	reply, err := l.executionControl(ctx, req)
	job := reply.ExecutionReceipt
	if !errors.Is(err, os.ErrNotExist) || job == nil || job.Phase != executionTerminalPhase || job.LaunchOutcome != "not_started" {
		t.Fatalf("missing working directory: receipt %+v, error %v", job, err)
	}

	dir := filepath.Join(l.sessionsDir, job.SessionID)
	t.Run("conflicting worker socket", func(t *testing.T) {
		listener, err := net.Listen("unix", paths.Socket(dir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		requireDiscoveryBlocked(t, l)
	})

	l.launch = f.launch
	f.service.Listens = nil
	f.sync(t)
	if status := f.manager.Status(f.service.Name); status.State != protocol.DemandRunning || f.launches.Load() != 1 {
		t.Errorf("new route: %+v, launches %d", status, f.launches.Load())
	}
	f.supervise(t)
	if status := f.manager.Status(f.service.Name); status.State != protocol.DemandRunning || f.launches.Load() != 1 {
		t.Errorf("after supervision: %+v, launches %d", status, f.launches.Load())
	}
	if _, err := os.Stat(paths.Log(dir)); err != nil {
		t.Fatalf("failed launch log: %v", err)
	}
	replay, err := l.executionControl(ctx, req)
	if r := replay.ExecutionReceipt; err != nil || r == nil || r.Instance != job.Instance || r.LaunchOutcome != "not_started" {
		t.Fatalf("replayed job: %+v, error %v", r, err)
	}
}

func TestDiscoveryRequiresMatchingReservationFromAnotherBoot(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	ref, err := worker.ReservePreferring(l.sessionsDir, session.Managed, "J1HM")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(l.sessionsDir, ref.ID)
	ref.BootID = "previous-boot"
	write := func(r session.Reservation) {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".reservation"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(ref)
	if _, found, err := l.findLabelled(t.Context(), "serve /dev"); err != nil || found {
		t.Fatalf("prior boot blocked discovery: found=%t err=%v", found, err)
	}
	ref.ID = "7CMQ"
	write(ref)
	requireDiscoveryBlocked(t, l)
}

func TestDiscoveryRejectsLinkedSessionDirectory(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	target := filepath.Join(l.sessionsDir, "empty")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	ageSessionDirectory(t, target)
	if err := os.Symlink("empty", filepath.Join(l.sessionsDir, "7CMQ")); err != nil {
		t.Fatal(err)
	}
	requireDiscoveryBlocked(t, l)
}

func TestDiscoveryAfterFailedReserve(t *testing.T) {
	// Only the child may change the process-wide file limit and signal handling.
	const child = "MESH_TEST_RESERVATION_WRITE_FAILURE"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDiscoveryAfterFailedReserve$") //nolint:gosec // re-execute this test binary with a fixed selector
		cmd.Env = append(os.Environ(), child+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("reservation write failure: %v\n%s", err, output)
		}
		return
	}

	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	signal.Ignore(syscall.SIGXFSZ)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{}); err != nil {
		t.Fatal(err)
	}
	ref, err := worker.Reserve(l.sessionsDir, session.Managed)
	if !errors.Is(err, syscall.EFBIG) {
		t.Fatalf("Reserve = %v, want a failed write", err)
	}
	dir := filepath.Join(l.sessionsDir, ref.ID)
	if _, err := os.Stat(filepath.Join(dir, ".barrier")); err != nil {
		t.Fatalf("missing reservation barrier: %v", err)
	}
	requireDiscoveryBlocked(t, l)
	ageSessionDirectory(t, dir)
	if _, found, err := l.findLabelled(t.Context(), "serve /dev"); err != nil || found {
		t.Fatalf("failed reservation blocked discovery: found=%t err=%v", found, err)
	}
}

func TestDiscoveryChecksEveryReservationRemnant(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	dir := filepath.Join(l.sessionsDir, "7CMQ")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".tmp-partial", ".barrier", "worker.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ageSessionDirectory(t, dir)
		if _, found, err := l.findLabelled(t.Context(), "serve /dev"); err != nil || found {
			t.Fatalf("discovery after adding %s: found=%t err=%v", name, found, err)
		}
	}
	if err := os.Symlink("worker.log", filepath.Join(dir, ".tmp-link")); err != nil {
		t.Fatal(err)
	}
	ageSessionDirectory(t, dir)
	requireDiscoveryBlocked(t, l)
}
