package cli

import (
	"context"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

const (
	usageReadbackDelay    = time.Second
	usageUnavailableRetry = 20 * time.Second
	usageUnscheduleRetry  = 3 * time.Minute
)

func (a *application) dashboardUsageWatch() func(context.Context, func(DashboardUsageUpdate)) {
	read, setupErr := a.configuredUsageReader()
	return func(ctx context.Context, publish func(DashboardUsageUpdate)) {
		if ctx.Err() != nil {
			return
		}
		if setupErr != nil {
			publish(DashboardUsageUpdate{Err: setupErr})
			return
		}
		watchCollectorUsage(ctx, read, publish)
	}
}

func watchCollectorUsage(ctx context.Context, read usageReader, publish func(DashboardUsageUpdate)) {
	for ctx.Err() == nil {
		report, err := read(ctx)
		if ctx.Err() != nil {
			break
		}
		publish(DashboardUsageUpdate{Report: report, Err: err})
		if err := waitState(ctx, usageWatchDelay(report)); err != nil {
			return
		}
	}
}

func usageWatchDelay(report *protocol.UsageReport) time.Duration {
	if report == nil {
		return usageUnavailableRetry
	}
	var next time.Time
	for _, source := range report.Sources {
		if source.Status == "collecting" {
			return usageReadbackDelay
		}
		if source.Status == usageStatusDisabled || source.Status == "paused" || source.Status == "needs-login" {
			continue
		}
		if source.NextAttemptAt != nil && (next.IsZero() || source.NextAttemptAt.Before(next)) {
			next = *source.NextAttemptAt
		}
	}
	if next.IsZero() {
		return usageUnscheduleRetry
	}
	return max(usageReadbackDelay, next.Sub(report.GeneratedAt))
}
