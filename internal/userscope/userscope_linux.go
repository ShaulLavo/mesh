//go:build linux

package userscope

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	callTimeout   = 2 * time.Second
	settleTimeout = time.Second
)

// InUserJob checks kernel placement. A missing bus address in a caller's
// environment does not prove the job is outside a user manager.
func InUserJob() bool {
	return inUserJob(cgroup(os.Getpid()), os.Getuid())
}

func inUserJob(path string, uid int) bool {
	_, unit, managed := strings.Cut(path, "/user@"+strconv.Itoa(uid)+".service/")
	return managed && unit != "app.slice/mesh.service"
}

func cgroup(pid int) string {
	current, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return ""
	}
	return UnifiedCgroupPath(string(current))
}

// Place requests a scope outside the job's slice and waits for the kernel to
// confirm it. Keep a child unreaped until the manager has received its PID.
func Place(ctx context.Context, scope Scope, pid int) error {
	want := "/app.slice/" + scope.Unit
	current := cgroup(pid)
	if strings.HasSuffix(current, want) || current == "" && pid == os.Getpid() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	args := startArgs(scope, pid)
	cmd := exec.CommandContext(ctx, "busctl", args...) //nolint:gosec // scope names come from a validated session ID or child PID
	// A job can clear its environment or set a private XDG_RUNTIME_DIR.
	// The kernel still identifies its user manager. Give only busctl the
	// standard bus address, leaving the session environment unchanged.
	if inUserJob(current, os.Getuid()) && os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		cmd.Env = append(cmd.Environ(), fmt.Sprintf("DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/%d/bus", os.Getuid()))
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("own scope %s: %w: %s", scope.Unit, err, strings.TrimSpace(string(output)))
	}
	return awaitJoin(pid, want)
}

// awaitJoin waits for the move, which lands when systemd starts the scope and
// can trail the call. A child forked before it would stay in the old cgroup.
func awaitJoin(pid int, unit string) error {
	deadline := time.Now().Add(settleTimeout)
	// systemd usually moves us within a few milliseconds, so look again soon.
	for pause := time.Millisecond; time.Now().Before(deadline); pause = min(pause*2, 10*time.Millisecond) {
		if strings.HasSuffix(cgroup(pid), unit) {
			return nil
		}
		time.Sleep(pause)
	}
	return fmt.Errorf("own scope %s: not joined within %s", unit, settleTimeout)
}

func startArgs(scope Scope, pid int) []string {
	properties := []string{
		"PIDs", "au", "1", strconv.Itoa(pid),
		"Description", "s", scope.Description,
		"CollectMode", "s", "inactive-or-failed",
		"Slice", "s", "app.slice",
	}
	args := []string{"--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
		"org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))", scope.Unit, "fail", "4"}
	args = append(args, properties...)
	return append(args, "0")
}

// UnifiedCgroupPath reads the cgroup v2 line of a /proc/PID/cgroup file.
func UnifiedCgroupPath(contents string) string {
	for line := range strings.SplitSeq(contents, "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return path
		}
	}
	return ""
}
