package worker

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/session"
)

// startArguments runs a process with a worker's arguments until the
// test ends.
func startArguments(t *testing.T, id, dir, script string) {
	t.Helper()
	scripts := t.TempDir()
	if err := os.WriteFile(filepath.Join(scripts, "session-worker"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	process := &exec.Cmd{Path: "/bin/sh", Dir: scripts, Args: []string{"mesh", "session-worker", "--id", id, "--dir", dir, "--", "sh"},
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true}}
	// The script reads from this pipe, so it stays open.
	if _, err := process.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	output, err := process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-process.Process.Pid, syscall.SIGKILL)
		_ = process.Wait()
	})
	if _, err := io.ReadFull(output, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
}

func TestObserveWorkersFindsAWorkerByItsArguments(t *testing.T) {
	root := filepath.Join(t.TempDir(), "with a space")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := errors.Join(os.MkdirAll(root, 0o700), os.Symlink(root, alias)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "7K3D")
	startArguments(t, "7K3D", dir, "sleep 600 &\necho\nwait\n")
	table := ObserveWorkers()
	for path, want := range map[string]SessionLife{
		dir:                                LifeRunning,
		filepath.Join(alias, "7K3D"):       LifeRunning,
		filepath.Join(root, "0THR"):        LifeGone,
		filepath.Join(t.TempDir(), "7K3D"): LifeGone,
	} {
		if life, doubt := table.Session(path, session.CommandProcess{}); life != want || doubt != "" {
			t.Errorf("session in %s = %d %q, want %d", path, life, doubt, want)
		}
	}
}

func TestSessionLifeTellsAFinishingWorkerFromARunningOne(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "7K3D")
	startArguments(t, "7K3D", dir, "echo\nread line\n")
	if life, _ := ObserveWorkers().Session(dir, session.CommandProcess{}); life != LifeFinishing {
		t.Fatalf("worker without a command = %d, want finishing", life)
	}
}

// A worker's child carries the worker's arguments until it runs the command,
// so two processes can answer to one session.
func TestSessionLifeAsksTheWorkerAndNotItsNewChild(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "7K3D")
	const childless, busy = "echo\nread line\n", "sleep 600 &\necho\nwait\n"
	startArguments(t, "7K3D", dir, childless)
	startArguments(t, "7K3D", dir, busy)
	startArguments(t, "7K3D", dir, childless)
	if life, _ := ObserveWorkers().Session(dir, session.CommandProcess{}); life != LifeRunning {
		t.Fatalf("worker beside childless processes = %d, want running", life)
	}
}

func TestSessionLifeNeedsAReadableProcessTableToEndASession(t *testing.T) {
	table := WorkerTable{workers: map[string][]runningWorker{}, err: errors.New("process list is unavailable")}
	life, doubt := table.Session(filepath.Join(t.TempDir(), "7K3D"), session.CommandProcess{})
	if life != LifeUnknown || !strings.Contains(doubt, "process list is unavailable") {
		t.Fatalf("unreadable process table = %d %q", life, doubt)
	}
}

func TestSessionLifeKeepsACommandThatOutlivesItsWorker(t *testing.T) {
	birth := CaptureProcessBirth(os.Getpid())
	if birth == nil {
		t.Fatal("missing birth of this process")
	}
	dir := filepath.Join(t.TempDir(), "7K3D")
	command := session.CommandProcess{PID: os.Getpid(), Birth: *birth}
	if life, doubt := ObserveWorkers().Session(dir, command); life != LifeOrphaned || doubt == "" {
		t.Fatalf("command without a worker = %d %q", life, doubt)
	}
	command.Birth.Ticks, command.Birth.Usec = command.Birth.Ticks+1, command.Birth.Usec+1
	if life, _ := ObserveWorkers().Session(dir, command); life != LifeGone {
		t.Fatalf("reused process = %d, want gone", life)
	}
}

// A process that has ended stays in the process list until its parent collects
// it. It must neither count as running nor make the list unreadable.
func TestSessionLifeIgnoresAnEndedCommandNobodyCollected(t *testing.T) {
	process := exec.Command("/bin/sh", "-c", "read line")
	input, err := process.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Wait() })
	birth := CaptureProcessBirth(process.Process.Pid)
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if birth == nil {
		t.Fatal("missing birth of the command")
	}
	dir := filepath.Join(t.TempDir(), "7K3D")
	command := session.CommandProcess{PID: process.Process.Pid, Birth: *birth}
	deadline := time.Now().Add(30 * time.Second)
	for {
		life, doubt := ObserveWorkers().Session(dir, command)
		if life == LifeGone {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("ended command = %d %q, want gone", life, doubt)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReservationShowsWhetherAnythingWasLaunched(t *testing.T) {
	root := t.TempDir()
	ref, err := Reserve(root, session.Managed)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, ref.ID)
	other := ref
	other.Instance = strings.Repeat("a", len(ref.Instance))
	if !NeverLaunched(root, ref) || NeverLaunched(root, other) {
		t.Fatal("an unused reservation must speak for its own start and no other")
	}
	if err := ReleaseReservation(root, other); err == nil {
		t.Fatal("released another start's reservation")
	}
	if err := os.WriteFile(paths.Meta(dir), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if NeverLaunched(root, ref) || ReleaseReservation(root, ref) == nil {
		t.Fatal("a published session was treated as an unused reservation")
	}
	if err := errors.Join(os.Remove(paths.Meta(dir)), os.WriteFile(paths.Log(dir), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if NeverLaunched(root, ref) {
		t.Fatal("a launch that created its log counts as never launched")
	}
	for range 2 {
		if err := ReleaseReservation(root, ref); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) || !NeverLaunched(root, ref) {
		t.Fatalf("released reservation: %v", err)
	}
}

// The daemon looks at every process once after a session ends.
func BenchmarkObserveWorkers(b *testing.B) {
	for b.Loop() {
		if table := ObserveWorkers(); table.err != nil {
			b.Fatal(table.err)
		}
	}
}
