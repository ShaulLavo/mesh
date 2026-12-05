package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/shaul/mesh/internal/privacy"
	"github.com/shaul/mesh/internal/usagefeed"
	"github.com/spf13/cobra"
)

type providerUsageSource struct {
	ID            string     `json:"id"`
	Status        string     `json:"status"`
	AttemptedAt   *time.Time `json:"attemptedAt"`
	NextAttemptAt *time.Time `json:"nextAttemptAt"`
}

type providerUsageReport struct {
	SchemaVersion int                   `json:"schemaVersion"`
	Snapshot      *usagefeed.Snapshot   `json:"snapshot"`
	Sources       []providerUsageSource `json:"sources"`
}

const (
	usageSourceDisabled    = "disabled"
	usageSourceCacheError  = "cache-error"
	usageSourceUnavailable = "unavailable"
	usageSourceRetained    = "retained"
)

func (a *application) usageCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show provider quota from the shared dashboard cache",
		Long: "Show provider quota from the shared dashboard cache. The source is\n" +
			"dashboard.usageFeedURL in Mesh's hosts.json. Both commands reuse the\n" +
			"last attempt for three minutes and keep the last valid snapshot if\n" +
			"the feed is unavailable. Observation times remain unchanged.\n\n" +
			"JSON includes schemaVersion, snapshot, and sources. The snapshot is\n" +
			"null when there is no reading. Source status is available, retained,\n" +
			"unavailable, disabled, or cache-error. A configured feed with no snapshot\n" +
			"exits with failure.",
		Example: "  mesh usage\n  mesh usage --json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runProviderUsage(cmd, asJSON, a.privacy)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the versioned usage report as JSON")
	return cmd
}

func runProviderUsage(cmd *cobra.Command, asJSON bool, mask *privacy.Mask) error {
	value, err := readDashboardFeed()
	if err != nil {
		return fmt.Errorf("read dashboard usage configuration: %w", err)
	}
	var result usagefeed.Result
	status := usageSourceDisabled
	if value.URL != "" {
		feed, err := usagefeed.New(usagefeed.Config{URL: value.URL})
		if err != nil {
			result.CacheErr = err
		}
		if feed != nil {
			result = feed.Refresh(cmd.Context())
		}
		status = usageSourceStatus(result)
	}
	report := providerUsageReport{SchemaVersion: 1, Snapshot: result.Snapshot, Sources: []providerUsageSource{{
		ID: "feed", Status: status, AttemptedAt: usageReportTime(result.AttemptedAt), NextAttemptAt: usageReportTime(result.NextFetchAt),
	}}}
	if mask != nil && report.Snapshot != nil {
		maskUsageAccounts(report.Snapshot.Accounts, mask)
	}
	if err := writeUsageReport(cmd.OutOrStdout(), report, asJSON); err != nil {
		return fmt.Errorf("write usage report: %w", err)
	}
	if status == usageSourceCacheError && result.Snapshot == nil {
		return errors.New("no usage snapshot available because the local cache failed")
	}
	if status == usageSourceUnavailable {
		return errors.New("no usage snapshot available from the configured feed")
	}
	return nil
}

func maskUsageAccounts(accounts []usagefeed.Account, mask *privacy.Mask) {
	for i := range accounts {
		account := &accounts[i]
		account.ID = mask.Value("account-id", account.ID)
		account.Label = mask.Value("account", account.Label)
		account.Plan = mask.Text(account.Plan)
		account.Provider = mask.Text(account.Provider)
		maskUsageWindows(account.Windows, mask)
	}
}

func maskUsageWindows(windows []usagefeed.Window, mask *privacy.Mask) {
	for i := range windows {
		window := &windows[i]
		window.ID = mask.Text(window.ID)
		window.Label = mask.Text(window.Label)
		window.Source = mask.Text(window.Source)
	}
}

func usageSourceStatus(result usagefeed.Result) string {
	if result.CacheErr != nil {
		return usageSourceCacheError
	}
	if !result.Failing {
		return "available"
	}
	if result.Snapshot != nil {
		return usageSourceRetained
	}
	return usageSourceUnavailable
}

func usageReportTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

func writeUsageReport(out io.Writer, report providerUsageReport, asJSON bool) error {
	if asJSON {
		if err := json.NewEncoder(out).Encode(report); err != nil {
			return fmt.Errorf("encode usage report: %w", err)
		}
		return nil
	}
	if _, err := io.WriteString(out, usageReportText(report, time.Now())); err != nil {
		return fmt.Errorf("print usage report: %w", err)
	}
	return nil
}

func usageReportText(report providerUsageReport, now time.Time) string {
	var text strings.Builder
	switch report.Sources[0].Status {
	case usageSourceDisabled:
		return "No usage feed configured. Set dashboard.usageFeedURL in Mesh's hosts.json.\n"
	case usageSourceCacheError:
		if report.Snapshot == nil {
			return "Local usage cache unavailable.\n"
		}
		text.WriteString("Local usage cache unavailable. Showing the last snapshot.\n")
	case usageSourceUnavailable:
		return "Usage feed unavailable.\n"
	case usageSourceRetained:
		text.WriteString("Usage feed unavailable. Showing the last snapshot.\n")
	}
	if len(report.Snapshot.Accounts) == 0 {
		text.WriteString("No accounts in the usage feed.\n")
	}
	for _, account := range report.Snapshot.Accounts {
		appendUsageAccount(&text, account, now)
	}
	return text.String()
}

func appendUsageAccount(text *strings.Builder, account usagefeed.Account, now time.Time) {
	fmt.Fprintf(text, "%s · %s · %s\n", account.Provider, account.Label, account.Plan)
	if len(account.Windows) == 0 {
		text.WriteString("  No quota readings\n")
	}
	for _, window := range account.Windows {
		fmt.Fprintln(text, usageWindowText(window, now))
	}
}

func usageWindowText(window usagefeed.Window, now time.Time) string {
	line := "  " + window.Label + " · usage unknown"
	if window.UsedPercent != nil {
		line = fmt.Sprintf("  %s · %g%% used", window.Label, *window.UsedPercent)
	}
	if window.ResetsAt != nil {
		line += " · reset " + window.ResetsAt.Format(time.RFC3339)
	}
	if window.LastSeenAt != nil {
		age := " · seen "
		if window.HistoricAt(now) {
			age = " · stale · seen "
		}
		line += age + window.LastSeenAt.Format(time.RFC3339)
	}
	return line
}
