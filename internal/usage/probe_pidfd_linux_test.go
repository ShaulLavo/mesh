//go:build linux

package usage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAntigravityZombieLeaderDoesNotProveGroupExit(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if errors.Is(err, exec.ErrNotFound) {
		t.Skip("C compiler is unavailable for the Linux thread-group fixture")
	}
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	binary := buildZombieLeader(ctx, t, cc)
	child := exec.CommandContext(ctx, binary) //nolint:gosec // private compiled fixture.
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	pid := child.Process.Pid
	waitForZombieLeader(ctx, t, pid)
	ticks, err := antigravityProcessTicks(pid)
	if err != nil {
		t.Fatal(err)
	}
	if gone, err := antigravityProcessGone(pid, ticks); gone || err != nil {
		t.Fatalf("zombie leader still has a live thread: gone=%t err=%v", gone, err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if gone, err := antigravityProcessGone(pid, ticks); !gone || err != nil {
		t.Fatalf("reaped process was not proven gone: gone=%t err=%v", gone, err)
	}
}

func buildZombieLeader(ctx context.Context, t *testing.T, cc string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "zombie-leader")
	const c = `
#include <pthread.h>
#include <unistd.h>
static void *linger(void *unused) {
    (void)unused;
    for (;;) pause();
}
int main(void) {
    pthread_t background;
    if (pthread_create(&background, NULL, linger, NULL) != 0) return 1;
    pthread_exit(NULL);
}
`
	build := exec.CommandContext(ctx, cc, "-x", "c", "-pthread", "-o", binary, "-") //nolint:gosec // compiler and output belong to the test.
	build.Stdin = strings.NewReader(c)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build thread-group fixture: %v: %s", err, out)
	}
	return binary
}

func waitForZombieLeader(ctx context.Context, t *testing.T, pid int) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status")) //nolint:gosec // test fixture PID.
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(status), "State:\tZ") && strings.Contains(string(status), "Threads:\t2") {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal(fmt.Errorf("wait for zombie-leader fixture: %w", ctx.Err()))
		}
	}
}
