package usage

import (
	"context"
	"encoding/json"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

type claudeCache struct {
	Account struct {
		UUID string `json:"accountUuid"`
		Plan string `json:"organizationType"`
	} `json:"oauthAccount"`
	Quota struct {
		UUID        string                     `json:"accountUuid"`
		FetchedAtMS float64                    `json:"fetchedAtMs"`
		Utilization map[string]json.RawMessage `json:"utilization"`
	} `json:"cachedUsageUtilization"`
}

func NewClaudeSource(path string) Source {
	return Source{
		ID:       SourceClaude,
		Provider: "claude",
		Identity: func(ctx context.Context) (string, error) {
			cache, err := readClaudeCache(ctx, path)
			if err != nil {
				return "", err
			}
			return opaqueProviderID("claude", cache.Account.UUID), nil
		},
		Read: func(ctx context.Context) ([]protocol.UsageAccount, error) {
			cache, err := readClaudeCache(ctx, path)
			if err != nil {
				return nil, err
			}
			return []protocol.UsageAccount{claudeQuotaAccount(cache, time.Now().UTC())}, nil
		},
	}
}

func readClaudeCache(ctx context.Context, path string) (claudeCache, error) {
	var cache claudeCache
	data, _, err := providerFile(ctx, path, false, maxProviderFile)
	if err != nil {
		return cache, err
	}
	if err := decodeProviderJSON(data, &cache); err != nil {
		return cache, err
	}
	if cache.Account.UUID == "" {
		return cache, ErrNeedsLogin
	}
	return cache, nil
}

func claudeQuotaAccount(cache claudeCache, now time.Time) protocol.UsageAccount {
	account := protocol.UsageAccount{
		ID: opaqueProviderID("claude", cache.Account.UUID), Provider: "claude",
		Label: "Local account", Plan: providerPlan(cache.Account.Plan), State: statusNoData,
		Source: SourceClaude, Routing: protocol.UsageRouting{Mode: "single"},
		Windows: []protocol.UsageWindow{},
	}
	observed := providerObserved(providerEpochTime(cache.Quota.FetchedAtMS/1000), now)
	if observed == nil || cache.Account.UUID != cache.Quota.UUID {
		return account
	}
	account.CheckedAt = observed
	account.Windows = claudeQuotaWindows(cache.Quota.Utilization, observed)
	if len(account.Windows) != 0 {
		account.State = statusReady
		account.LastSeenAt = observed
	}
	return account
}

type claudeWindowDefinition struct {
	id      string
	label   string
	scope   string
	minutes float64
}

var claudeWindows = [...]claudeWindowDefinition{
	{id: "five_hour", label: "5-hour", minutes: 300},
	{id: "seven_day", label: "Weekly", minutes: 10080},
	{id: "seven_day_opus", label: "Weekly Opus", scope: "opus", minutes: 10080},
	{id: "seven_day_sonnet", label: "Weekly Sonnet", scope: "sonnet", minutes: 10080},
}

type claudeExtraQuota struct {
	Enabled     *bool    `json:"is_enabled"`
	Utilization *float64 `json:"utilization"`
}

func claudeQuotaWindows(values map[string]json.RawMessage, observed *time.Time) []protocol.UsageWindow {
	windows := make([]protocol.UsageWindow, 0, len(claudeWindows)+1)
	var extra claudeExtraQuota
	_ = json.Unmarshal(values["extra_usage"], &extra)
	for _, def := range claudeWindows {
		window, ok := claudeQuotaWindow(def, values[def.id], observed, extra.Enabled)
		if ok {
			windows = append(windows, window)
		}
	}
	percent := providerPercent(extra.Utilization)
	if extra.Enabled != nil && *extra.Enabled && percent != nil {
		windows = append(windows, protocol.UsageWindow{
			ID: "extra_usage", Label: "Extra usage", UsedPercent: percent,
			Status: providerWindowStatus(percent, nil), LastSeenAt: observed, Source: SourceClaude,
		})
	}
	return windows
}

func claudeQuotaWindow(def claudeWindowDefinition, raw json.RawMessage, observed *time.Time, covered *bool) (protocol.UsageWindow, bool) {
	var detail struct {
		Utilization *float64        `json:"utilization"`
		Reset       json.RawMessage `json:"resets_at"`
	}
	if json.Unmarshal(raw, &detail) != nil {
		return protocol.UsageWindow{}, false
	}
	var reset string
	if len(detail.Reset) == 0 || json.Unmarshal(detail.Reset, &reset) != nil {
		return protocol.UsageWindow{}, false
	}
	percent := providerPercent(detail.Utilization)
	if percent == nil {
		return protocol.UsageWindow{}, false
	}
	return protocol.UsageWindow{
		ID: def.id, Label: def.label, Scope: def.scope, UsedPercent: percent,
		ResetsAt: providerISOTime(reset), WindowMinutes: &def.minutes,
		Status: providerWindowStatus(percent, covered), LastSeenAt: observed, Source: SourceClaude,
	}, true
}
