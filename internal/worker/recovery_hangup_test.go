package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/testenv"
)

// orphanedSession is a session whose worker was just killed, with its command
// told to hang up but not yet gone. onHangup is what the command does then.
func orphanedSession(t *testing.T, onHangup string) (RecoveryRuntime, session.CommandProcess) {
	t.Helper()
	root := testenv.SocketTempDir(t)
	dir := filepath.Join(root, "7K3D")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("/bin/sh", "-c", "trap '"+onHangup+"' HUP\nsleep 600 &\necho\nwhile :; do wait; done\n") //nolint:gosec // the test's own script
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	pid := command.Process.Pid
	collected := make(chan struct{})
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-collected
	})
	_, readErr := io.ReadFull(output, make([]byte, 1))
	birth := CaptureProcessBirth(pid)
	go func() { _ = command.Wait(); close(collected) }()
	if readErr != nil || birth == nil {
		t.Fatalf("command did not start: %v, birth %v", readErr, birth)
	}
	meta := Meta{ID: "7K3D", State: StateRunning, BootID: BootID(), Cwd: root, Command: []string{"/bin/sh"}, PID: pid, ProcessBirth: birth}
	if err := errors.Join(WriteMeta(dir, meta), syscall.Kill(pid, syscall.SIGHUP)); err != nil {
		t.Fatal(err)
	}
	return RecoveryRuntime{SessionsDir: root, HostID: "test-host"}, meta.CommandProcess()
}

func TestRecoveryLetsAHungUpCommandEnd(t *testing.T) {
	runtime, _ := orphanedSession(t, "sleep 0.3; exit")
	source, err := runtime.Inspect(t.Context(), "7K3D")
	if err != nil || source.State != StateInterrupted {
		t.Fatalf("recovery right after the worker died = %+v %v, want interrupted", source, err)
	}
}

func TestRecoveryStartsNothingBesideACommandThatIgnoresTheHangup(t *testing.T) {
	runtime, command := orphanedSession(t, "")
	runtime.Executable = filepath.Join(t.TempDir(), "no-mesh")
	_, err := recovery.Recover(t.Context(), recovery.Config{SessionsDir: runtime.SessionsDir, HostID: runtime.HostID,
		Runtime: runtime, BootID: BootID()}, recovery.Request{SessionID: "7K3D"})
	want := fmt.Sprintf("session 7K3D may still run: its worker is gone but its command still runs as process %d. End that process first", command.PID)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("recovery beside a running command: %v, want %q", err, want)
	}
	if !commandAlive(command) {
		t.Fatal("recovery ended the command")
	}
	entries, err := os.ReadDir(runtime.SessionsDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("recovery made a second session: %v %v", entries, err)
	}
}

func TestRecoveryStopsWaitingWhenItIsCancelled(t *testing.T) {
	runtime, _ := orphanedSession(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := runtime.Inspect(ctx, "7K3D"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled recovery = %v, want its context's error", err)
	}
}
