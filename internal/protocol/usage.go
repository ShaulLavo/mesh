package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	TypeUsageRead   = "usage.read"
	TypeUsageResult = "usage.result"
	MaxUsageBytes   = 64 << 10
	StaleUsageAfter = 15 * time.Minute
)

// UsageReport preserves publication time separately from upstream observation times.
type UsageReport struct {
	SchemaVersion int            `json:"schemaVersion"`
	GeneratedAt   time.Time      `json:"generatedAt"`
	CollectorID   string         `json:"collectorId"`
	Sources       []UsageSource  `json:"sources"`
	Accounts      []UsageAccount `json:"accounts"`
}

type UsageSource struct {
	ID            string     `json:"id"`
	Provider      string     `json:"provider"`
	Status        string     `json:"status"`
	AttemptedAt   *time.Time `json:"attemptedAt"`
	NextAttemptAt *time.Time `json:"nextAttemptAt"`
}

type UsageAccount struct {
	ResetCreditsAvailable *int           `json:"resetCreditsAvailable,omitempty"`
	SubscriptionUntil     *time.Time     `json:"subscriptionUntil,omitempty"`
	Native                bool           `json:"native,omitempty"`
	LimitReached          *bool          `json:"limitReached,omitempty"`
	PaidCredits           *bool          `json:"paidCredits,omitempty"`
	ID                    string         `json:"id"`
	Provider              string         `json:"provider"`
	Label                 string         `json:"label"`
	Plan                  string         `json:"plan"`
	CheckedAt             *time.Time     `json:"checkedAt"`
	LastSeenAt            *time.Time     `json:"lastSeenAt"`
	State                 string         `json:"state"`
	Source                string         `json:"source"`
	Routing               UsageRouting   `json:"routing"`
	Windows               []UsageWindow  `json:"windows"`
	Cooldown              *UsageCooldown `json:"cooldown"`
	Credits               *UsageCredits  `json:"credits,omitempty"`
}

type UsageCredits struct {
	HasCredits *bool   `json:"hasCredits,omitempty"`
	Balance    float64 `json:"balance"`
	Unlimited  bool    `json:"unlimited"`
}

func (credits *UsageCredits) UnmarshalJSON(data []byte) error {
	var fields struct {
		HasCredits *bool    `json:"hasCredits"`
		Balance    *float64 `json:"balance"`
		Unlimited  *bool    `json:"unlimited"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return fmt.Errorf("usage: invalid credits")
	}
	if fields.Balance == nil || fields.Unlimited == nil {
		return fmt.Errorf("usage: incomplete credits")
	}
	*credits = UsageCredits{HasCredits: fields.HasCredits, Balance: *fields.Balance, Unlimited: *fields.Unlimited}
	return nil
}

type UsageRouting struct {
	Mode         string     `json:"mode"`
	Active       *bool      `json:"active"`
	LastServedAt *time.Time `json:"lastServedAt"`
}

type UsageWindow struct {
	Scope         string     `json:"scope,omitempty"`
	ID            string     `json:"id"`
	Label         string     `json:"label"`
	UsedPercent   *float64   `json:"usedPercent"`
	ResetsAt      *time.Time `json:"resetsAt"`
	WindowMinutes *float64   `json:"windowMinutes"`
	Status        string     `json:"status"`
	LastSeenAt    *time.Time `json:"lastSeenAt"`
	Source        string     `json:"source"`
}

type UsageCooldown struct {
	Reason     string     `json:"reason"`
	Until      *time.Time `json:"until"`
	ObservedAt time.Time  `json:"observedAt"`
	Source     string     `json:"source"`
}

func (w UsageWindow) HistoricSource() bool {
	return !usageSource(w.Source)
}

func (w UsageWindow) HistoricAt(now time.Time) bool {
	return w.HistoricSource() || w.LastSeenAt == nil || now.Sub(*w.LastSeenAt) >= StaleUsageAfter
}

func (report UsageReport) Validate() error {
	if report.SchemaVersion != 1 || !usageTimestamp(&report.GeneratedAt) || !usageText(report.CollectorID) || report.Sources == nil {
		return fmt.Errorf("usage: invalid report")
	}
	ids := make(map[string]bool, len(report.Sources))
	for _, source := range report.Sources {
		if ids[source.ID] || !validUsageSource(source) {
			return fmt.Errorf("usage: invalid source result")
		}
		ids[source.ID] = true
	}
	if err := ValidateUsageAccounts(report.Accounts); err != nil {
		return err
	}
	data, err := json.Marshal(report)
	if err != nil || len(data) > MaxUsageBytes {
		return fmt.Errorf("usage: report exceeds the wire limit")
	}
	return nil
}

func validUsageSource(source UsageSource) bool {
	return usageText(source.ID) && usageText(source.Provider) &&
		usageOneOf(source.Status, "available", "retained", "unavailable", "collecting", "needs-login", "paused", "disabled", "cache-error") &&
		usageTimestamp(source.AttemptedAt) && usageTimestamp(source.NextAttemptAt)
}

func ValidateUsageAccounts(accounts []UsageAccount) error {
	if accounts == nil {
		return fmt.Errorf("usage: missing accounts")
	}
	ids := make(map[string]bool, len(accounts))
	for _, account := range accounts {
		if ids[account.ID] || !usageText(account.ID) || !usageText(account.Provider) || !usageText(account.Label) || !usageText(account.Plan) {
			return fmt.Errorf("usage: invalid account identity")
		}
		ids[account.ID] = true
		if err := validateUsageAccount(account); err != nil {
			return err
		}
	}
	return nil
}

func validateUsageAccount(account UsageAccount) error {
	if err := validateUsageAccountMetadata(account); err != nil {
		return err
	}
	ids := make(map[string]bool, len(account.Windows))
	for _, window := range account.Windows {
		if ids[window.ID] || !usageText(window.ID) || !usageText(window.Label) || (window.Scope != "" && !usageText(window.Scope)) {
			return fmt.Errorf("usage: invalid window identity")
		}
		ids[window.ID] = true
		if err := validateUsageWindow(window); err != nil {
			return err
		}
	}
	return nil
}

func validateUsageAccountMetadata(account UsageAccount) error {
	if !usageOneOf(account.State, "ready", "cooldown", "disabled", "no-data", "unknown") || !usageSource(account.Source) || !usageOneOf(account.Routing.Mode, "single", "rotating", "unknown") || account.Windows == nil {
		return fmt.Errorf("usage: invalid account state")
	}
	if !usageTimestamp(account.CheckedAt) || !usageTimestamp(account.LastSeenAt) || !usageTimestamp(account.Routing.LastServedAt) || !usageTimestamp(account.SubscriptionUntil) {
		return fmt.Errorf("usage: invalid account timestamp")
	}
	if !validUsageCredits(account.Credits) || account.ResetCreditsAvailable != nil && *account.ResetCreditsAvailable < 0 {
		return fmt.Errorf("usage: invalid credits")
	}
	if account.Cooldown != nil {
		if err := validateUsageCooldown(*account.Cooldown); err != nil {
			return err
		}
	}
	return nil
}

func validUsageCredits(credits *UsageCredits) bool {
	return credits == nil || usageFinite(credits.Balance) && credits.Balance >= 0
}

func validateUsageWindow(window UsageWindow) error {
	if !usageOneOf(window.Status, "allowed", "warning", "exhausted", "unknown") || !usageText(window.Source) {
		return fmt.Errorf("usage: invalid window state")
	}
	if window.UsedPercent != nil && (!usageFinite(*window.UsedPercent) || *window.UsedPercent < 0 || *window.UsedPercent > 100 || window.LastSeenAt == nil) {
		return fmt.Errorf("usage: invalid observed percentage")
	}
	if window.WindowMinutes != nil && (!usageFinite(*window.WindowMinutes) || *window.WindowMinutes <= 0) {
		return fmt.Errorf("usage: invalid window duration")
	}
	if !usageTimestamp(window.ResetsAt) || !usageTimestamp(window.LastSeenAt) {
		return fmt.Errorf("usage: invalid window timestamp")
	}
	return nil
}

func validateUsageCooldown(cooldown UsageCooldown) error {
	if !usageOneOf(cooldown.Reason, "unknown", "credential_quota", "quota", "cloudflare_challenge", "model_not_supported", "invalid_grant", "unauthorized", "payment_required", "not_found", "transient_error") || !usageSource(cooldown.Source) || !usageTimestamp(&cooldown.ObservedAt) || !usageTimestamp(cooldown.Until) {
		return fmt.Errorf("usage: invalid cooldown")
	}
	return nil
}

func usageSource(value string) bool {
	return usageOneOf(value, "claude-local", "codex-native", "codex-proxy", "antigravity-cli")
}
func usageFinite(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }
func usageOneOf(value string, choices ...string) bool {
	for _, choice := range choices {
		if value == choice {
			return true
		}
	}
	return false
}
func usageTimestamp(value *time.Time) bool {
	if value == nil {
		return true
	}
	_, offset := value.Zone()
	return !value.IsZero() && offset == 0 && value.Year() >= 1 && value.Year() <= 9999
}
func usageText(value string) bool {
	if len(value) == 0 || len(value) > 128 || strings.TrimSpace(value) != value || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) || unicode.Is(unicode.Cf, character) {
			return false
		}
	}
	return true
}
