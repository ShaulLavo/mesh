package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/release"
)

func TestDashboardRestartAfterHealthyLocalBuildAndTerminalCleanup(t *testing.T) {
	old, next := release.Build{Digest: "old"}, release.Build{Digest: "new"}
	cleaned, calls := false, 0
	argv, env := []string{"mesh", "dashboard", "--wall", "--theme", "nord"}, []string{"TERM=linux", "KEEP=value"}
	restart := dashboardRestart{current: old, argv: argv, env: env,
		installed: func(build release.Build) (string, error) {
			if build != next {
				t.Fatalf("unexpected target build: %+v", build)
			}
			return "/installed/mesh", nil
		},
		exec: func(_ context.Context, _ release.Build, path string, args, environment []string) error {
			calls++
			if !cleaned || path != "/installed/mesh" || !reflect.DeepEqual(args, argv) || !reflect.DeepEqual(environment, env) {
				t.Fatal("exec lost terminal cleanup, installed path, argv or env")
			}
			return nil
		},
	}
	input := DashboardInput{Watch: func(ctx context.Context, publish func(DashboardHostView)) error {
		for _, view := range []DashboardHostView{
			{Host: DashboardHost{Local: false}, Build: next, Connection: StateReachable, LastReply: time.Now()},
			{Host: DashboardHost{Local: true}, Build: next, Connection: StateUnreachable},
			{Host: DashboardHost{Local: true}, Build: old, Connection: StateReachable, LastReply: time.Now()},
			{Host: DashboardHost{Local: true}, Build: next, Connection: StateReachable, LastReply: time.Now()},
		} {
			publish(view)
		}
		<-ctx.Done()
		return nil
	}}
	runner := func(ctx context.Context, input DashboardInput) error {
		err := input.Watch(ctx, func(DashboardHostView) {})
		cleaned = true
		return err
	}
	if err := restart.run(t.Context(), input, runner); err != nil || calls != 1 {
		t.Fatalf("restart: calls=%d err=%v", calls, err)
	}
}

func TestDashboardFailedExecContinuesOnceWithNotice(t *testing.T) {
	attempts, runs := 0, 0
	restart := dashboardRestart{current: release.Build{Digest: "old"},
		installed: func(release.Build) (string, error) { return "/installed/mesh", nil },
		exec: func(context.Context, release.Build, string, []string, []string) error {
			attempts++
			return errors.New("permission denied\nsecond line")
		},
	}
	input := DashboardInput{Watch: func(ctx context.Context, publish func(DashboardHostView)) error {
		publish(DashboardHostView{Host: DashboardHost{Local: true}, Build: release.Build{Digest: "new"}, Connection: StateReachable, LastReply: time.Now()})
		if runs == 1 {
			<-ctx.Done()
		}
		return nil
	}}
	runner := func(ctx context.Context, input DashboardInput) error {
		runs++
		if runs == 2 && (!strings.Contains(input.Notice, "permission denied") || strings.ContainsAny(input.Notice, "\r\n")) {
			t.Fatalf("missing one-line failure notice: %q", input.Notice)
		}
		if runs > 2 {
			t.Fatal("restart loop")
		}
		return input.Watch(ctx, func(DashboardHostView) {})
	}
	if err := restart.run(t.Context(), input, runner); err != nil || attempts != 1 || runs != 2 {
		t.Fatalf("failed exec: attempts=%d runs=%d err=%v", attempts, runs, err)
	}
}

func TestDashboardRestartWaitsForManagedImage(t *testing.T) {
	checks, attempts := 0, 0
	restart := dashboardRestart{current: release.Build{Digest: "old"},
		installed: func(release.Build) (string, error) {
			checks++
			if checks == 1 {
				return "", nil
			}
			return "/installed/mesh", nil
		},
		exec: func(context.Context, release.Build, string, []string, []string) error { attempts++; return nil },
	}
	input := DashboardInput{Watch: func(ctx context.Context, publish func(DashboardHostView)) error {
		view := DashboardHostView{Host: DashboardHost{Local: true}, Build: release.Build{Digest: "new"}, Connection: StateReachable, LastReply: time.Now()}
		publish(view)
		if ctx.Err() != nil {
			t.Fatal("restarted before a managed image was available")
		}
		publish(view)
		<-ctx.Done()
		return nil
	}}
	if err := restart.run(t.Context(), input, func(ctx context.Context, input DashboardInput) error {
		return input.Watch(ctx, func(DashboardHostView) {})
	}); err != nil || attempts != 1 || checks != 2 {
		t.Fatalf("health gate: checks=%d attempts=%d err=%v", checks, attempts, err)
	}
}

func TestDashboardInstalledTargetRequiresMatchingImage(t *testing.T) {
	path, build := dashboardManagedFixture(t)
	if target, err := dashboardInstalledTarget(t.Context(), build, path); target != path || err != nil {
		t.Fatalf("managed target: %q %v", target, err)
	}
	if target, err := dashboardInstalledTarget(t.Context(), build, ""); target != "" || err != nil {
		t.Fatalf("unknown executable triggered restart: %q %v", target, err)
	}
	if err := os.WriteFile(path, []byte("different image"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := dashboardInstalledTarget(t.Context(), build, path); err == nil {
		t.Fatal("different installed image accepted")
	}
}

func dashboardManagedFixture(t *testing.T) (string, release.Build) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	path := filepath.Join(root, ".local", "bin", "mesh")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	contents := []byte("healthy daemon image")
	sum := sha256.Sum256(contents)
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return canonical, release.Build{Digest: hex.EncodeToString(sum[:])}
}

func TestDashboardWatchPublishesVerifiedBuildWithSnapshot(t *testing.T) {
	host := HostRecord{ID: "local", MachineName: "local", MeshIdentity: "identity"}
	build := release.Build{Digest: "new"}
	dial := reviewControlDial(t, func(host HostRecord, request protocol.Control) *protocol.Control {
		if request.Type == protocol.TypeHostInfo {
			return &protocol.Control{Type: protocol.TypeHostInfoResult, Host: &protocol.HostInfo{ID: host.ID, MeshIdentity: host.MeshIdentity, Build: &build}}
		}
		return reviewSnapshot(host)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watcher := NewStateWatcher(dial)
	view := StateView{Sections: map[string]ObservedSection{}}
	err := watcher.watchOnce(ctx, host, protocol.StateWatch{Topics: []string{protocol.TopicSessions}}, &view, func(state StateView) {
		if state.Build != build || state.Connection != StateReachable || state.LastReply.IsZero() {
			t.Fatalf("snapshot lost verified build: %+v", state)
		}
		cancel()
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := view.Apply(*reviewSnapshot(host), time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	if view.Build != build {
		t.Fatal("resync discarded build")
	}
}

func TestDashboardFailedWatchSetupClearsRetainedBuild(t *testing.T) {
	host := HostRecord{ID: "local", MachineName: "local", MeshIdentity: "identity"}
	build := release.Build{Digest: "new"}
	dial := reviewControlDial(t, func(host HostRecord, request protocol.Control) *protocol.Control {
		if request.Type == protocol.TypeHostInfo {
			return &protocol.Control{Type: protocol.TypeHostInfoResult, Host: &protocol.HostInfo{ID: host.ID, MeshIdentity: host.MeshIdentity, Build: &build}}
		}
		return &protocol.Control{Type: protocol.TypeError, Message: "state unavailable"}
	})
	watcher := NewStateWatcher(dial)
	view := StateView{Build: build, LastReply: time.Now(), Sections: map[string]ObservedSection{}}
	if err := watcher.watchOnce(t.Context(), host, protocol.StateWatch{Topics: []string{protocol.TopicSessions}}, &view, func(StateView) { t.Fatal("failed setup published success") }); err == nil {
		t.Fatal("setup failure lost")
	}
	if view.Build.Digest != "" {
		t.Fatal("failed setup retained restart-eligible build")
	}
}

func TestDashboardParentCancellationSkipsExec(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restart := dashboardRestart{current: release.Build{Digest: "old"},
		installed: func(release.Build) (string, error) { return "/installed/mesh", nil },
		exec: func(context.Context, release.Build, string, []string, []string) error {
			t.Fatal("exec after parent cancellation")
			return nil
		},
	}
	input := DashboardInput{Watch: func(ctx context.Context, publish func(DashboardHostView)) error {
		publish(DashboardHostView{Host: DashboardHost{Local: true}, Build: release.Build{Digest: "new"}, Connection: StateReachable, LastReply: time.Now()})
		<-ctx.Done()
		return nil
	}}
	if err := restart.run(ctx, input, func(ctx context.Context, input DashboardInput) error {
		err := input.Watch(ctx, func(DashboardHostView) {})
		cancel()
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDashboardReplacementDuringTerminalCleanupSkipsExec(t *testing.T) {
	path, build := dashboardManagedFixture(t)
	runs := 0
	restart := dashboardRestart{current: release.Build{Digest: "old"},
		installed: func(build release.Build) (string, error) { return dashboardInstalledTarget(t.Context(), build, path) },
		exec: func(ctx context.Context, build release.Build, path string, _, _ []string) error {
			if err := verifyDashboardImage(ctx, path, build); err != nil {
				return err
			}
			t.Fatal("executed image that does not match the healthy daemon")
			return nil
		},
	}
	input := DashboardInput{Watch: func(ctx context.Context, publish func(DashboardHostView)) error {
		publish(DashboardHostView{Host: DashboardHost{Local: true}, Build: build, Connection: StateReachable, LastReply: time.Now()})
		if runs == 1 {
			<-ctx.Done()
		}
		return nil
	}}
	err := restart.run(t.Context(), input, func(ctx context.Context, input DashboardInput) error {
		runs++
		if runs == 2 && !strings.Contains(input.Notice, "differs from the healthy daemon") {
			t.Fatalf("missing replacement notice: %q", input.Notice)
		}
		err := input.Watch(ctx, func(DashboardHostView) {})
		if runs == 1 {
			replacement := filepath.Join(filepath.Dir(path), "replacement")
			if err := os.WriteFile(replacement, []byte("unvalidated replacement"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
		}
		return err
	})
	if err != nil || runs != 2 {
		t.Fatalf("replacement handoff: runs=%d err=%v", runs, err)
	}
}

func TestDashboardKeepsUnmanagedExecutableAfterHealthyDaemonObservation(t *testing.T) {
	installed, build := dashboardManagedFixture(t)
	currentPath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Clean(currentPath) == filepath.Clean(installed) {
		t.Fatal("test process unexpectedly executes the managed fixture")
	}
	observations, executions := 0, 0
	restart := dashboardRestart{current: release.Current(),
		installed: func(build release.Build) (string, error) {
			return dashboardInstalledTarget(t.Context(), build, currentPath)
		},
		exec: func(context.Context, release.Build, string, []string, []string) error {
			executions++
			return nil
		},
	}
	input := DashboardInput{Watch: func(_ context.Context, publish func(DashboardHostView)) error {
		publish(DashboardHostView{Host: DashboardHost{Local: true}, Build: build, Connection: StateReachable, LastReply: time.Now()})
		return nil
	}}
	err = restart.run(t.Context(), input, func(ctx context.Context, input DashboardInput) error {
		return input.Watch(ctx, func(DashboardHostView) { observations++ })
	})
	if err != nil || executions != 0 || observations != 1 {
		t.Fatalf("unmanaged dashboard handoff: observations=%d executions=%d err=%v", observations, executions, err)
	}
}
