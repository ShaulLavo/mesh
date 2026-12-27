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
	selfCgroup    = "/proc/self/cgroup"
	callTimeout   = 2 * time.Second
	settleTimeout = time.Second
)

// Join moves the calling process into scope and returns once it is there. A
// process outside cgroup v2 or already in the scope is left alone. After an
// error the process keeps its old placement and can carry on.
func Join(ctx context.Context, scope Scope) error {
	current, err := os.ReadFile(selfCgroup)
	if err != nil {
		return nil //nolint:nilerr // without cgroup information there is nothing to leave
	}
	path := UnifiedCgroupPath(string(current))
	if path == "" || strings.HasSuffix(path, "/"+scope.Unit) {
		return nil
	}
	if scope.Slice == "" {
		scope.Slice = parentSlice(path)
	}
	if err := PlaceChild(ctx, scope, os.Getpid()); err != nil {
		return err
	}
	return awaitJoin(scope.Unit)
}

// PlaceChild asks the manager for a private OOM group. The caller must keep
// the process unreaped until the manager has received the request.
func PlaceChild(ctx context.Context, scope Scope, pid int) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	args := startArgs(scope, pid)
	if output, err := exec.CommandContext(ctx, "busctl", args...).CombinedOutput(); err != nil { //nolint:gosec // fixed program; callers build the unit name from a validated ID or a PID
		return fmt.Errorf("own scope %s: %w: %s", scope.Unit, err, strings.TrimSpace(string(output)))
	}
	return nil
}

// awaitJoin waits for the move, which lands when systemd starts the scope and
// can trail the call. A child forked before it would stay in the old cgroup.
func awaitJoin(unit string) error {
	deadline := time.Now().Add(settleTimeout)
	// systemd usually moves us within a few milliseconds, so look again soon.
	for pause := time.Millisecond; time.Now().Before(deadline); pause = min(pause*2, 10*time.Millisecond) {
		current, err := os.ReadFile(selfCgroup)
		if err == nil && strings.HasSuffix(UnifiedCgroupPath(string(current)), "/"+unit) {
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
	}
	count := 3
	if scope.Slice != "" {
		properties = append(properties, "Slice", "s", scope.Slice)
		count++
	}
	args := []string{"--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
		"org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))", scope.Unit, "fail", strconv.Itoa(count)}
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

// parentSlice names the slice that holds the unit at path, if it is a slice.
func parentSlice(path string) string {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) < 2 {
		return ""
	}
	parent := segments[len(segments)-2]
	if !strings.HasSuffix(parent, ".slice") {
		return ""
	}
	return parent
}
