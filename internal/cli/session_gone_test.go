package cli

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/worker"
)

// Without a daemon the CLI forgets sessions by itself. macOS refuses a
// connection to a living worker whose queue is full, so a refusal must not
// be enough to forget the session.
func TestForgetWithoutADaemonKeepsASessionWhoseWorkerRefuses(t *testing.T) {
	setupLocalCommandTest(t)
	writeLocalSessionDir(t, "PR0B", worker.StateDetached)
	dir, err := paths.SessionDir("PR0B")
	if err != nil {
		t.Fatal(err)
	}
	setWorkerProbe(t, func(string) error { return syscall.ECONNREFUSED })
	stop := startWorkerArguments(t, dir)
	current, err := Find("PR0B")
	if err != nil {
		t.Fatal(err)
	}
	if current.State() != worker.StateDetached {
		t.Fatalf("living session = %s", current.State())
	}
	if err := forgetLocalSession(t.Context(), current); err == nil {
		t.Fatal("forgot a session whose worker runs")
	}
	if _, err := os.Lstat(paths.Forgotten(dir)); err == nil {
		t.Fatal("marked a living session as forgotten")
	}
	stop()
	if err := forgetLocalSession(t.Context(), current); err != nil {
		t.Fatalf("forget a session without a worker: %v", err)
	}
}

// startWorkerArguments runs a process with a worker's arguments and one
// child, as a worker has.
func startWorkerArguments(t *testing.T, dir string) func() {
	t.Helper()
	scripts := t.TempDir()
	if err := os.WriteFile(filepath.Join(scripts, "session-worker"), []byte("sleep 600 &\necho\nwait\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	process := &exec.Cmd{Path: "/bin/sh", Dir: scripts, Args: []string{"mesh", "session-worker", "--id", filepath.Base(dir), "--dir", dir},
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true}}
	output, err := process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = syscall.Kill(-process.Process.Pid, syscall.SIGKILL)
		_ = process.Wait()
	}
	t.Cleanup(stop)
	if _, err := bufio.NewReader(output).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	return stop
}
