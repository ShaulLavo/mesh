package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/privacy"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/spf13/cobra"
)

const (
	usageReadTimeout       = 10 * time.Second
	usageStatusDisabled    = "disabled"
	usageStatusUnavailable = "unavailable"
)

type usageReader func(context.Context) (*protocol.UsageReport, error)

func (a *application) configuredUsageReader() (usageReader, error) {
	config, err := loadHostConfig()
	if err != nil {
		return nil, err
	}
	target, err := usageCollector(config)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (*protocol.UsageReport, error) {
		return readCollectorUsage(ctx, a.dependencies.DialPassive, target)
	}, nil
}

func usageCollector(config hostConfig) (HostRecord, error) {
	state, err := paths.StateDirPath()
	if err != nil {
		return HostRecord{}, fmt.Errorf("locate Mesh state: %w", err)
	}
	local, err := identity.Load(state)
	if err != nil {
		return HostRecord{}, fmt.Errorf("load local Mesh identity: %w", err)
	}
	if config.UsageCollector == "" || config.UsageCollector == local.ID {
		return HostRecord{ID: local.ID, MeshIdentity: local.ID, local: true}, nil
	}
	for _, host := range config.Hosts {
		if host.ID == config.UsageCollector && host.MeshIdentity == config.UsageCollector {
			return host, nil
		}
	}
	return HostRecord{}, errors.New("usageCollector needs an adopted host with the same pinned identity in hosts.json")
}

func readCollectorUsage(ctx context.Context, dial HostDialer, target HostRecord) (*protocol.UsageReport, error) {
	ctx, cancel := context.WithTimeout(ctx, usageReadTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read usage: %w", err)
	}
	id, err := newDaemonRequestID()
	if err != nil {
		return nil, err
	}
	conn, err := dial(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("connect to usage collector: %w", err)
	}
	defer func() { _ = conn.Close() }()
	reply, err := controlRequest(ctx, conn, protocol.Control{Type: protocol.TypeUsageRead, RequestID: id})
	if err != nil {
		return nil, err
	}
	if reply.Type != protocol.TypeUsageResult || reply.Usage == nil {
		return nil, errors.New("the Mesh daemon did not return a usage report")
	}
	if reply.Usage.CollectorID != target.ID {
		return nil, errors.New("the usage collector returned another Mesh identity")
	}
	if err := reply.Usage.Validate(); err != nil {
		return nil, errors.New("the usage collector returned an invalid report")
	}
	return reply.Usage, nil
}

func (a *application) usageCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show provider quota from the Mesh daemon",
		Long: "Read provider quota from the same Mesh daemon as the dashboard. " +
			"Set usageCollector in hosts.json to an adopted host's Mesh identity. " +
			"The local daemon is the default.\n\n" +
			"JSON includes schemaVersion, collectorId, generatedAt, sources, and accounts. " +
			"Source attempt times are separate from quota observation times.",
		Example: "  mesh usage\n  mesh usage --json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runProviderUsage(cmd, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the versioned usage report as JSON")
	cmd.AddCommand(usageRearmCommand())
	return cmd
}

func usageRearmCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "rearm-antigravity",
		Short:   "Rearm Antigravity collection on this machine",
		Long:    "Clear a collection stop through the local daemon after signing in outside Mesh. The last attempt still sets the minimum wait.",
		Example: "  mesh usage rearm-antigravity",
		Args:    cobra.NoArgs,
		RunE:    rearmAntigravity,
	}
}

func rearmAntigravity(cmd *cobra.Command, _ []string) error {
	state, err := paths.StateDirPath()
	if err != nil {
		return fmt.Errorf("locate Mesh daemon: %w", err)
	}
	id, err := newDaemonRequestID()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), usageReadTimeout)
	defer cancel()
	response, err := daemonControlRequest(ctx, filepath.Join(state, "daemon.sock"),
		protocol.Control{Type: protocol.TypeUsageRearm, RequestID: id})
	if err != nil {
		return err
	}
	switch response.Type {
	case protocol.TypeError:
		return daemonResponseError("rearm Antigravity", response.Message, response.ErrorCode)
	case protocol.TypeOK:
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Antigravity collection rearmed."); err != nil {
			return fmt.Errorf("print rearm result: %w", err)
		}
		return nil
	default:
		return errors.New("Mesh daemon returned an unexpected rearm response")
	}
}

func (a *application) runProviderUsage(cmd *cobra.Command, asJSON bool) error {
	read, err := a.configuredUsageReader()
	if err != nil {
		return err
	}
	report, err := read(cmd.Context())
	if err != nil {
		return err
	}
	maskUsageReport(report, a.privacy)
	return writeUsageReport(cmd.OutOrStdout(), report, asJSON)
}

func maskUsageReport(report *protocol.UsageReport, mask *privacy.Mask) {
	if mask == nil {
		return
	}
	report.CollectorID = mask.Value("host-id", report.CollectorID)
	for i := range report.Accounts {
		account := &report.Accounts[i]
		account.ID = mask.Value("account-id", account.ID)
		account.Label = mask.Value("account", account.Label)
		maskUsageWindows(account.Windows, mask)
	}
}

func maskUsageWindows(windows []protocol.UsageWindow, mask *privacy.Mask) {
	for i := range windows {
		windows[i].ID = mask.Text(windows[i].ID)
		windows[i].Label = mask.Text(windows[i].Label)
		windows[i].Scope = mask.Text(windows[i].Scope)
	}
}

func writeUsageReport(out io.Writer, report *protocol.UsageReport, asJSON bool) error {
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

func usageReportText(report *protocol.UsageReport, now time.Time) string {
	var text strings.Builder
	for _, source := range report.Sources {
		if notice := UsageSourceNotice(source); notice != "" {
			fmt.Fprintln(&text, notice)
		}
	}
	for _, account := range report.Accounts {
		appendUsageAccount(&text, account, now)
	}
	if text.Len() == 0 {
		return "No quota readings on the selected Mesh daemon.\n"
	}
	return text.String()
}

func appendUsageAccount(text *strings.Builder, account protocol.UsageAccount, now time.Time) {
	fmt.Fprintf(text, "%s · %s · %s\n", account.Provider, account.Label, account.Plan)
	if account.LimitReached != nil && *account.LimitReached {
		text.WriteString("  Plan limit reached\n")
	}
	if account.Credits != nil && account.Credits.Unlimited {
		text.WriteString("  Credits unlimited\n")
	}
	if account.Credits != nil && !account.Credits.Unlimited {
		fmt.Fprintf(text, "  Credits %g\n", account.Credits.Balance)
	}
	for _, window := range account.Windows {
		fmt.Fprintln(text, usageWindowText(window, now))
	}
}

func UsageSourceNotice(source protocol.UsageSource) string {
	status := usageSourceStatusText(source.Status)
	if status == "" {
		return ""
	}
	return source.Provider + " · " + status
}

func usageSourceStatusText(status string) string {
	switch status {
	case "collecting":
		return "Collecting…"
	case "retained":
		return "Showing the last readings"
	case "needs-login":
		return "Needs login"
	case "paused":
		return "Collection paused"
	case "cache-error":
		return "Usage cache unavailable"
	case usageStatusUnavailable:
		return "Quota unavailable"
	default:
		return ""
	}
}

func usageWindowText(window protocol.UsageWindow, now time.Time) string {
	line := "  " + window.Label + " · usage unknown"
	if window.UsedPercent != nil {
		line = fmt.Sprintf("  %s · %g%% used", window.Label, *window.UsedPercent)
	}
	if window.ResetsAt != nil {
		if !now.Before(*window.ResetsAt) {
			line += " · reset passed "
		} else {
			line += " · resets "
		}
		line += window.ResetsAt.Format(time.RFC3339)
	}
	if window.LastSeenAt != nil {
		if window.HistoricAt(now) {
			line += " · stale"
		}
		line += " · seen " + window.LastSeenAt.Format(time.RFC3339)
	}
	return line
}
