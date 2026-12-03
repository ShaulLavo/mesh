package worker

import (
	"errors"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/session/execution"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/testenv"
)

func TestLaunchDetachedRejectsInvalidConfigBeforeCreatingState(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	tests := []struct {
		name string
		cfg  LaunchConfig
	}{
		{name: "missing sessions directory", cfg: LaunchConfig{Command: []string{"sh"}}},
		{name: "missing command", cfg: LaunchConfig{SessionsDir: root}},
		{name: "empty executable", cfg: LaunchConfig{SessionsDir: root, Command: []string{""}}},
		{name: "oversized terminal", cfg: LaunchConfig{SessionsDir: root, Command: []string{"sh"}, Cols: maxTerminalDimension + 1, Rows: 24}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := LaunchDetached(tt.cfg); err == nil {
				t.Fatal("LaunchDetached accepted invalid configuration")
			}
		})
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("invalid launches created state at %s", root)
	}
}

func TestReserveSessionDirCreatesDistinctPrivateDirectories(t *testing.T) {
	root := t.TempDir()
	firstID, firstDir, err := testReservationDirectory(t, root)
	if err != nil {
		t.Fatal(err)
	}
	secondID, secondDir, err := testReservationDirectory(t, root)
	if err != nil {
		t.Fatal(err)
	}
	if firstID == secondID || firstDir == secondDir {
		t.Fatalf("reserved duplicate sessions %q and %q", firstID, secondID)
	}
	for _, dir := range []string{firstDir, secondDir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o700 {
			t.Fatalf("session directory %s mode = %o, want 700", dir, mode)
		}
		marker, err := os.Stat(paths.Launching(dir))
		if err != nil {
			t.Fatal(err)
		}
		if mode := marker.Mode().Perm(); mode != 0o600 {
			t.Fatalf("launch marker %s mode = %o, want 600", marker.Name(), mode)
		}
	}
}

func TestLaunchDetachedCleansReservationWhenProcessCannotStart(t *testing.T) {
	root := t.TempDir()
	_, err := LaunchDetached(LaunchConfig{
		SessionsDir: root,
		Executable:  filepath.Join(t.TempDir(), "missing-mesh"),
		Command:     []string{"sh"},
	})
	if err == nil {
		t.Fatal("LaunchDetached with missing executable succeeded")
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("failed launch left state entries: %v", entries)
	}
}

func TestWithTermReplacesTheServiceEnvironment(t *testing.T) {
	t.Parallel()

	// The daemon is a service with no TERM, so a session inherited none and
	// shell startup that branches on the terminal type took the wrong path.
	got := withTerm([]string{"HOME=/home/x", "TERM=dumb", "PATH=/usr/bin"}, "xterm-256color")
	want := []string{"HOME=/home/x", "PATH=/usr/bin", "TERM=xterm-256color"}
	if !slices.Equal(got, want) {
		t.Fatalf("withTerm() = %q, want %q", got, want)
	}
	if only := withTerm([]string{"HOME=/home/x"}, "screen"); !slices.Equal(only, []string{"HOME=/home/x", "TERM=screen"}) {
		t.Fatalf("withTerm() on an env without TERM = %q", only)
	}
	// An empty term must not add a bare TERM= that overrides a real one later.
	if unchanged := withTerm([]string{"TERM=vt100"}, ""); !slices.Equal(unchanged, []string{"TERM=vt100"}) {
		t.Fatalf("withTerm() with no term = %q", unchanged)
	}
}

func TestWithSessionIdentityReplacesTheParentSession(t *testing.T) {
	t.Parallel()

	got := withSessionIdentity([]string{
		"PATH=/usr/bin",
		MeshHostIDVariable + "=parent-host",
		MeshSessionIDVariable + "=OLD1",
	}, "current-host", "7K3D")
	want := []string{
		"PATH=/usr/bin",
		MeshHostIDVariable + "=current-host",
		MeshSessionIDVariable + "=7K3D",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("session environment = %q, want %q", got, want)
	}
}

func TestRecoveryLaunchFailureRetainsItsReservation(t *testing.T) {
	root := t.TempDir()
	ref, err := Reserve(root, session.Recovery)
	id, dir := ref.ID, filepath.Join(root, ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = LaunchDetached(LaunchConfig{SessionsDir: root, Reservation: testReservationReference(t, root, id), RecoveredFrom: "7K3D", Executable: filepath.Join(root, "missing-mesh"), Command: []string{"sh"}})
	var failed *recovery.LaunchFailure
	if !errors.As(err, &failed) {
		t.Fatalf("pre-start error is not a proven launch failure: %v", err)
	}
	if _, err := os.Stat(paths.Launching(dir)); err != nil {
		t.Fatalf("lost recovery reservation: %v", err)
	}
}

func TestReservedMetadataFromCurrentBootCannotLaunchAgain(t *testing.T) {
	root := t.TempDir()
	id, dir, err := testReservationDirectory(t, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteMeta(dir, Meta{ID: id, BootID: BootID()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := launchSessionDir(LaunchConfig{SessionsDir: root, Reservation: testReservationReference(t, root, id)}); err == nil {
		t.Fatal("current-boot metadata allowed another launch")
	}
}

func TestGenericReservationCannotAdoptOldMetadata(t *testing.T) {
	if BootID() == "" {
		t.Skip("platform has no boot identity")
	}
	root := t.TempDir()
	id, dir, err := testReservationDirectory(t, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteMeta(dir, Meta{ID: id, BootID: "previous-boot"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := launchSessionDir(LaunchConfig{SessionsDir: root, Reservation: testReservationReference(t, root, id)}); err == nil {
		t.Fatal("generic reservation adopted old-boot metadata")
	}
	meta, err := ReadMeta(dir)
	if err != nil || meta.BootID != "previous-boot" {
		t.Fatalf("reservation check removed prior metadata: %+v %v", meta, err)
	}
}

func TestWaitForWorkerAcceptsAWorkerThatAlreadyFinished(t *testing.T) {
	dir := t.TempDir()
	code := 7
	now := time.Now()
	meta := Meta{ID: "7K3D", PID: 1, Command: []string{"true"}, State: StateRunning, CreatedAt: now}
	if err := WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if err := waitForWorker(dir, readinessWait{idle: 50 * time.Millisecond}, nil, nil); err == nil {
		t.Fatal("a published worker with no socket and no exit counted as ready")
	}
	meta.State, meta.ExitCode, meta.ExitedAt = StateExited, &code, &now
	if err := WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if err := waitForWorker(dir, readinessWait{idle: time.Second}, nil, nil); err != nil {
		t.Fatalf("a worker that recorded its exit before the dial: %v", err)
	}
}

func testReservationDirectory(t *testing.T, root string) (string, string, error) {
	t.Helper()
	ref, err := Reserve(root, session.Generic)
	return ref.ID, filepath.Join(root, ref.ID), err
}
func testReservationReference(t *testing.T, root, id string) *session.Reservation {
	t.Helper()
	files, err := execution.OpenFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = files.Close() }()
	var ref session.Reservation
	err = files.Read(filepath.Join(id, ".reservation"), &ref)
	if err != nil {
		t.Fatal(err)
	}
	return &ref
}

// A launch on a slow disk makes its durable writes one by one, renewing its
// session directory after each. Each renewal restarts the idle allowance, so
// the launch is ready even though it takes longer than one allowance in all.
func TestWaitForWorkerAllowsRenewalsBeyondIdleAllowance(t *testing.T) {
	dir := testenv.SocketTempDir(t)
	if err := os.WriteFile(paths.Launching(dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	published := make(chan error, 1)
	go func() {
		for range 8 {
			time.Sleep(40 * time.Millisecond)
			renewLaunch(dir)
		}
		listener, err := net.Listen("unix", paths.Socket(dir))
		if err != nil {
			published <- err
			return
		}
		t.Cleanup(func() { _ = listener.Close() })
		published <- os.Remove(paths.Launching(dir))
	}()
	if err := waitForWorker(dir, readinessWait{idle: 150 * time.Millisecond, limit: time.Minute}, nil, nil); err != nil {
		t.Fatalf("renewing launch reported as stuck: %v", err)
	}
	if err := <-published; err != nil {
		t.Fatal(err)
	}
}

// A worker that never renews is reported once the idle allowance passes.
func TestWaitForWorkerReportsIdleLaunch(t *testing.T) {
	dir := testenv.SocketTempDir(t)
	if err := os.WriteFile(paths.Launching(dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := waitForWorker(dir, readinessWait{idle: 50 * time.Millisecond, limit: time.Minute}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "phase=launch-marker-present bound=idle") {
		t.Fatalf("idle launch = %v, want a readiness timeout on the idle bound", err)
	}
}

// Renewals never extend a launch past its limit.
func TestWaitForWorkerStopsRenewalsAtLimit(t *testing.T) {
	dir := testenv.SocketTempDir(t)
	if err := os.WriteFile(paths.Launching(dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			renewLaunch(dir)
		}
	}()
	defer func() { close(stop); <-done }()
	err := waitForWorker(dir, readinessWait{idle: 200 * time.Millisecond, limit: 600 * time.Millisecond}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "phase=launch-marker-present bound=limit") {
		t.Fatalf("endless renewals = %v, want a readiness timeout on the limit", err)
	}
}
