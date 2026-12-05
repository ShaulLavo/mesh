package oneshot

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const parentDeathFixture = "MESH_ONESHOT_PARENT_DEATH_FIXTURE"

func TestPinnedChildStopsWhenLauncherIsHardKilled(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launcher := exec.CommandContext(t.Context(), executable, "-test.run=^TestParentDeathFixture$") //nolint:gosec // re-exec this test binary with one fixed fixture.
	launcher.Env = append(os.Environ(), parentDeathFixture+"=1")
	output, err := launcher.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := launcher.Start(); err != nil {
		t.Fatal(err)
	}
	stopLauncher := sync.OnceFunc(func() {
		_ = launcher.Process.Kill()
		_ = launcher.Wait()
	})
	defer stopLauncher()
	pid := readFixturePID(t, output)
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
		_ = unix.Close(fd)
	}()
	if fd < 0 || fd > math.MaxInt32 {
		t.Fatal("pidfd is outside the poll descriptor range")
	}
	exit := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} //nolint:gosec // fd was checked against the signed 32-bit range above.
	if n, err := unix.Poll(exit, 0); err != nil || n != 0 {
		t.Fatalf("child was not alive before the hard kill: %d, %v", n, err)
	}
	stopLauncher()
	if !waitProbeExit(exit) {
		t.Fatal("the launcher's child was still running after the hard kill")
	}
}

func readFixturePID(t *testing.T, output io.Reader) int {
	t.Helper()
	started := make(chan int, 1)
	go func() {
		scanner := bufio.NewScanner(output)
		scanner.Scan()
		pid, _ := strconv.Atoi(scanner.Text())
		started <- pid
	}()
	select {
	case pid := <-started:
		if pid > 0 {
			return pid
		}
		t.Fatal("launcher did not report its child PID")
	case <-time.After(hangCap):
		t.Fatal("launcher did not start the guarded child")
	}
	return 0
}

func waitProbeExit(exit []unix.PollFd) bool {
	deadline := time.Now().Add(hangCap)
	for time.Now().Before(deadline) {
		n, err := unix.Poll(exit, int(time.Until(deadline).Milliseconds()+1))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil && n == 1 && exit[0].Revents&unix.POLLIN != 0
	}
	return false
}

func TestParentDeathFixture(t *testing.T) {
	if os.Getenv(parentDeathFixture) != "1" {
		t.Skip("runs only as the parent-death fixture")
	}
	spec := shellSpec(t, "exec sleep 60", 32, 2*hangCap)
	spec.ParentDeath = true
	run, err := Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer run.StopNow()
	fmt.Println(run.PID())
	waitRun(t, run)
	t.Fatal("launcher was expected to be hard killed")
}
