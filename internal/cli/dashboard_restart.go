package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/update/local"
)

const dashboardHandoffTimeout = 1500 * time.Millisecond

type dashboardRestart struct {
	current   release.Build
	argv, env []string
	installed func(release.Build) (string, error)
	exec      func(context.Context, release.Build, string, []string, []string) error
}

type dashboardRestartTarget struct {
	path  string
	build release.Build
	err   error
}

const dashboardPrivacyRestartNotice = "Daemon binary changed; dashboard restart skipped in privacy mode. Restart manually after recording."

func (r dashboardRestart) run(ctx context.Context, input DashboardInput, dashboard DashboardFunc) error {
	// A different installed image may predate privacy support and silently ignore
	// MESH_PRIVACY. Keep the renderer that established the recording policy.
	if input.Privacy != nil {
		input.Watch = r.watchWhilePrivate(input.Watch)
		return dashboard(ctx, input)
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	next := input
	var target *dashboardRestartTarget
	next.Watch, target = r.watchForRestart(input.Watch, cancel)
	err := dashboard(run, next)
	cancel()
	if ctx.Err() != nil || (target.path == "" && target.err == nil) {
		return err
	}
	// The terminal runner restores modes and joins its readers before returning.
	if target.err == nil {
		target.err = r.handoff(ctx, target)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("dashboard restart canceled: %w", ctx.Err())
	}
	if target.err == nil {
		return nil
	}
	input.Notice = "Dashboard restart failed: " + dashboardText(input.Privacy.Value("error", target.err.Error()))
	return dashboard(ctx, input)
}

func (r dashboardRestart) handoff(ctx context.Context, target *dashboardRestartTarget) error {
	handoff, cancel := context.WithTimeout(ctx, dashboardHandoffTimeout)
	defer cancel()
	return r.exec(handoff, target.build, target.path, r.argv, r.env)
}

func (r dashboardRestart) watchWhilePrivate(watch DashboardWatch) DashboardWatch {
	return func(ctx context.Context, publish func(DashboardHostView)) error {
		return watch(ctx, func(view DashboardHostView) {
			if dashboardChangedBuild(view, r.current) {
				view.Notice = dashboardPrivacyRestartNotice
			}
			publish(view)
		})
	}
}

func (r dashboardRestart) watchForRestart(watch DashboardWatch, cancel context.CancelFunc) (DashboardWatch, *dashboardRestartTarget) {
	target := new(dashboardRestartTarget)
	return func(ctx context.Context, publish func(DashboardHostView)) error {
		return watch(ctx, func(view DashboardHostView) {
			if ctx.Err() != nil {
				return
			}
			if dashboardChangedBuild(view, r.current) {
				target.build = view.Build
				target.path, target.err = r.installed(view.Build)
				if target.path != "" || target.err != nil {
					cancel()
					return
				}
			}
			publish(view)
		})
	}, target
}

func dashboardChangedBuild(view DashboardHostView, current release.Build) bool {
	return view.Host.Local && view.Connection == StateReachable && !view.LastReply.IsZero() && current.Digest != "" && view.Build.Digest != "" && view.Build.Digest != current.Digest
}

func dashboardInstalledTarget(ctx context.Context, build release.Build, executingPath string) (string, error) {
	path, err := local.ManagedExecutable()
	if err != nil {
		return "", fmt.Errorf("find dashboard restart command: %w", err)
	}
	if executingPath == "" || path != filepath.Clean(executingPath) {
		return "", nil
	}
	if err := verifyDashboardImage(ctx, path, build); err != nil {
		return "", err
	}
	return path, nil
}

func verifyDashboardImage(ctx context.Context, path string, build release.Build) error {
	if err := release.VerifyExecutable(ctx, path, build.Digest); err != nil {
		return fmt.Errorf("installed Mesh differs from the healthy daemon: %w", err)
	}
	return nil
}
