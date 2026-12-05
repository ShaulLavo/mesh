package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/privacy"
	"github.com/shaul/mesh/internal/usagefeed"
)

func TestUsageReportShowsStaleZeroAndUnknown(t *testing.T) {
	now := time.Date(2026, 10, 2, 10, 20, 0, 0, time.UTC)
	seen := now.Add(-usagefeed.StaleAfter)
	zero := float64(0)
	report := providerUsageReport{
		Sources: []providerUsageSource{{ID: "feed", Status: usageSourceRetained}},
		Snapshot: &usagefeed.Snapshot{Accounts: []usagefeed.Account{{
			Provider: "fixture", Label: "Example account", Plan: "Test",
			Windows: []usagefeed.Window{
				{Label: "Session", UsedPercent: &zero, LastSeenAt: &seen, Source: "proxy-state"},
				{Label: "Weekly", UsedPercent: nil},
			},
		}}},
	}
	text := usageReportText(report, now)
	for _, want := range []string{"Showing the last snapshot", "Example account", "Session · 0% used · stale", "Weekly · usage unknown"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
}

func TestUsagePrivacyMasksAccountIdentity(t *testing.T) {
	accounts := []usagefeed.Account{{ID: "account-1234", Label: "local-account", Provider: "codex", Plan: "Pro"}}
	maskUsageAccounts(accounts, privacy.New())
	if accounts[0].ID == "account-1234" || accounts[0].Label == "local-account" {
		t.Fatal("private label or ID remained visible")
	}
	if accounts[0].Provider != "codex" || accounts[0].Plan != "Pro" {
		t.Fatal("public quota metadata was lost")
	}
}
