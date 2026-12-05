package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/protocol"
)

func TestDashboardUsageRetainsDisplayUntilCollectorReplies(t *testing.T) {
	model := usageFixture(t, "normal")
	account := model.usage.accounts[0].UsageAccount
	account.Label = "First reading"
	observed := model.now.Add(-18 * time.Minute)
	account.LastSeenAt = &observed
	report := protocol.UsageReport{GeneratedAt: model.now, Accounts: []protocol.UsageAccount{account}}
	model.applyUsage(cli.DashboardUsageUpdate{Report: &report})
	model.applyUsage(cli.DashboardUsageUpdate{Err: errors.New("collector unreachable")})
	frame := ansi.Strip(model.render())
	if !strings.Contains(frame, "collector unavailable") || !strings.Contains(frame, "First reading") {
		t.Fatal("an offline collector erased its previous dashboard reading")
	}
	report.Accounts[0].Label = "Settled reading"
	report.Accounts[0].Windows[0].UsedPercent = nil
	model.applyUsage(cli.DashboardUsageUpdate{Report: &report})
	frame = ansi.Strip(model.render())
	if !strings.Contains(frame, "Settled reading") || strings.Contains(frame, "First reading") || strings.Contains(frame, "collector unavailable") {
		t.Fatal("the settled reading did not replace the offline display")
	}
	if model.usage.accounts[0].Windows[0].UsedPercent != nil || !model.usage.accounts[0].LastSeenAt.Equal(observed) {
		t.Fatal("unknown quota or upstream time was replaced")
	}
	model.applyUsage(cli.DashboardUsageUpdate{Report: &protocol.UsageReport{}})
	if model.usageEnabled || model.usage.total != 0 {
		t.Fatal("a disabled collector retained quota")
	}
}
