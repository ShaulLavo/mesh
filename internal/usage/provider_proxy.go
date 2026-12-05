package usage

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

const proxyManagementPath = "/v0/management/auth-files"

type codexProxyReader struct {
	url, keyPath string
	client       *http.Client
	now          func() time.Time
}

func NewCodexProxySource(origin, keyPath string) Source {
	endpoint := proxyUsageURL(origin)
	dialer := net.Dialer{}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, errProviderRequest
		}
		if host == "localhost" {
			host = "127.0.0.1"
		}
		if !proxyLoopback(host) {
			return nil, errProviderRequest
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
		if err != nil {
			return nil, errProviderRequest
		}
		return conn, nil
	}}
	return newCodexProxySource(endpoint, keyPath, transport, time.Now)
}

func newCodexProxySource(endpoint, keyPath string, transport http.RoundTripper, now func() time.Time) Source {
	r := codexProxyReader{url: endpoint, keyPath: keyPath, client: newProviderHTTP(transport), now: now}
	return Source{ID: SourceProxy, Provider: providerCodex, Identity: r.identity, Read: r.read}
}

func proxyUsageURL(origin string) string {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		parsed.Path != "" && parsed.Path != "/" || !proxyLoopback(parsed.Hostname()) {
		return ""
	}
	parsed.Path = proxyManagementPath
	return parsed.String()
}

func proxyLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (r codexProxyReader) identity(ctx context.Context) (string, error) {
	if r.url == "" {
		return "", errProviderState
	}
	_, info, err := providerFile(ctx, r.keyPath, true, 4096)
	if err != nil {
		return "", proxySourceError(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errProviderState
	}
	return providerFingerprint(r.url, strconv.FormatUint(uint64(stat.Dev), 10), strconv.FormatUint(stat.Ino, 10),
		strconv.FormatInt(info.Size(), 10), info.ModTime().UTC().Format(time.RFC3339Nano)), nil
}

func (r codexProxyReader) read(ctx context.Context) ([]protocol.UsageAccount, error) {
	if r.url == "" {
		return nil, errProviderState
	}
	raw, _, err := providerFile(ctx, r.keyPath, true, 4096)
	if err != nil {
		return nil, proxySourceError(err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" || strings.ContainsAny(key, "\r\n\x00") {
		return nil, errProviderState
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return nil, errProviderRequest
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	var payload struct {
		Observed string            `json:"observed_at"`
		Files    []json.RawMessage `json:"files"`
	}
	if err := readProviderJSON(r.client, req, &payload); err != nil {
		return nil, proxySourceError(err)
	}
	if payload.Files == nil {
		return nil, errProviderPayload
	}
	return normalizeProxyFiles(payload.Files, payload.Observed, r.url, r.now().UTC())
}

func proxySourceError(err error) error {
	// This credential is for local administration, not a provider login.
	if errors.Is(err, ErrNeedsLogin) {
		return errProviderState
	}
	return err
}

type proxyAuthFile struct {
	ID          string                     `json:"id"`
	Index       string                     `json:"auth_index"`
	Provider    string                     `json:"provider"`
	Status      string                     `json:"status"`
	Disabled    bool                       `json:"disabled"`
	Unavailable bool                       `json:"unavailable"`
	RetryAfter  string                     `json:"next_retry_after"`
	Quota       proxyQuota                 `json:"quota"`
	Models      map[string]json.RawMessage `json:"model_quotas"`
	Cooldowns   []proxyCooldown            `json:"cooldowns"`
	Identity    struct {
		Account  string `json:"chatgpt_account_id"`
		ChatUser string `json:"chatgpt_user_id"`
		User     string `json:"user_id"`
		Plan     string `json:"plan_type"`
	} `json:"id_token"`
}

type proxyQuota struct {
	Observed string                     `json:"observed_at"`
	Signals  map[string]json.RawMessage `json:"signals"`
}

type proxyCooldown struct {
	Scope     string   `json:"scope"`
	Reason    string   `json:"reason"`
	Observed  string   `json:"observed_at"`
	Retry     string   `json:"retry_at"`
	Remaining *float64 `json:"remaining_seconds"`
}

func normalizeProxyFiles(files []json.RawMessage, observed, origin string, now time.Time) ([]protocol.UsageAccount, error) {
	accounts := make([]protocol.UsageAccount, 0, len(files))
	ids := make(map[string]bool, len(files))
	reference := providerObserved(providerISOTime(observed), now)
	for _, raw := range files {
		var file proxyAuthFile
		if json.Unmarshal(raw, &file) != nil {
			return nil, errProviderPayload
		}
		if file.Provider != providerCodex {
			continue
		}
		id := file.accountID(origin)
		if id == "" {
			continue
		}
		if ids[id] {
			return nil, errProviderPayload
		}
		ids[id] = true
		account := file.normalize(id, reference, now)
		accounts = append(accounts, account)
	}
	slices.SortFunc(accounts, func(a, b protocol.UsageAccount) int { return strings.Compare(a.ID, b.ID) })
	for i := range accounts {
		accounts[i].Label = "Proxy account " + strconv.Itoa(i+1)
	}
	return accounts, nil
}

func (f proxyAuthFile) accountID(origin string) string {
	user := f.Identity.ChatUser
	if user == "" {
		user = f.Identity.User
	}
	if f.Identity.Account != "" && user != "" {
		return opaqueProviderID(providerCodex, f.Identity.Account, user)
	}
	id := f.ID
	if id == "" {
		id = f.Index
	}
	if id == "" {
		return ""
	}
	return opaqueProviderID("codex-proxy", origin, id)
}

func (f proxyAuthFile) normalize(id string, managementObserved *time.Time, now time.Time) protocol.UsageAccount {
	windows, credits, coverage, observed := f.Quota.normalize(now, "")
	windows = mergeProxyModelWindows(windows, f.Models, now)
	cooldown := f.cooldown(managementObserved, now)
	account := protocol.UsageAccount{
		ID: id, Provider: providerCodex, Source: SourceProxy,
		Plan:      providerPlan(f.Quota.signalPlan(f.Identity.Plan)),
		CheckedAt: &now, State: statusNoData, Cooldown: cooldown, Credits: credits, PaidCredits: coverage,
		Routing: protocol.UsageRouting{Mode: "rotating", Active: f.routingActive(cooldown)},
		Windows: windows,
	}
	account.LastSeenAt = proxyWindowObservations(windows, coverage)
	if (credits != nil || coverage != nil) && observed != nil && (account.LastSeenAt == nil || observed.After(*account.LastSeenAt)) {
		account.LastSeenAt = observed
	}
	slices.SortStableFunc(windows, func(a, b protocol.UsageWindow) int {
		return strings.Compare(a.ID, b.ID)
	})
	account.State = f.state(cooldown, account.LastSeenAt)
	return account
}

func mergeProxyModelWindows(windows []protocol.UsageWindow, models map[string]json.RawMessage, now time.Time) []protocol.UsageWindow {
	for _, name := range slices.Sorted(maps.Keys(models)) {
		var detail proxyQuota
		if name == "" || json.Unmarshal(models[name], &detail) != nil {
			continue
		}
		modelWindows, _, _, _ := detail.normalize(now, name)
		for _, window := range modelWindows {
			windows = mergeProxyWindow(windows, window)
		}
	}
	return windows
}

func proxyWindowObservations(windows []protocol.UsageWindow, coverage *bool) *time.Time {
	var latest *time.Time
	for i := range windows {
		window := &windows[i]
		if latest == nil || window.LastSeenAt.After(*latest) {
			latest = window.LastSeenAt
		}
		if coverage != nil && *coverage && window.Status == statusExhausted {
			window.Status = statusWarning
		}
	}
	return latest
}

func (f proxyAuthFile) state(cooldown *protocol.UsageCooldown, observed *time.Time) string {
	switch {
	case f.Disabled || f.Status == statusDisabled:
		return statusDisabled
	case cooldown != nil:
		return "cooldown"
	case f.Unavailable:
		return statusUnknown
	case observed != nil:
		return statusReady
	default:
		return statusNoData
	}
}

func (f proxyAuthFile) routingActive(cooldown *protocol.UsageCooldown) *bool {
	if f.Disabled || f.Unavailable || f.Status == statusDisabled || cooldown != nil {
		value := false
		return &value
	}
	if f.Status == "active" {
		value := true
		return &value
	}
	return nil
}

func (f proxyAuthFile) cooldown(managementObserved *time.Time, now time.Time) *protocol.UsageCooldown {
	var latest *protocol.UsageCooldown
	for _, detail := range f.Cooldowns {
		candidate := detail.normalize(managementObserved, now, f.Unavailable)
		if candidate != nil && (latest == nil || candidate.Until != nil && (latest.Until == nil || candidate.Until.After(*latest.Until))) {
			latest = candidate
		}
	}
	if latest != nil {
		return latest
	}
	until := providerISOTime(f.RetryAfter)
	observed := managementObserved
	if observed == nil {
		observed = &now
	}
	if until == nil || !until.After(now) {
		return nil
	}
	return &protocol.UsageCooldown{Reason: statusUnknown, Until: until, ObservedAt: *observed, Source: SourceProxy}
}

func (d proxyCooldown) normalize(managementObserved *time.Time, now time.Time, unavailable bool) *protocol.UsageCooldown {
	if d.Scope != "credential" {
		return nil
	}
	observed := providerObserved(providerISOTime(d.Observed), now)
	if observed == nil {
		observed = managementObserved
	}
	until := providerISOTime(d.Retry)
	if until == nil && observed != nil && d.Remaining != nil && providerNumber(*d.Remaining, 31536000) {
		until = providerEpochTime(float64(observed.Unix()) + float64(observed.Nanosecond())/1e9 + *d.Remaining)
	}
	if until != nil && !until.After(now) || until == nil && (!unavailable || d.Remaining != nil) {
		return nil
	}
	if observed == nil {
		observed = &now
	}
	return &protocol.UsageCooldown{Reason: proxyCooldownReason(d.Reason), Until: until, ObservedAt: *observed, Source: SourceProxy}
}

func proxyCooldownReason(value string) string {
	switch value {
	case "credential_quota", "quota", "cloudflare_challenge", "model_not_supported",
		"invalid_grant", "unauthorized", "payment_required", "not_found", "transient_error":
		return value
	default:
		return statusUnknown
	}
}

type proxySignalMap map[string]string

func (q proxyQuota) signals() proxySignalMap {
	values := make(proxySignalMap, len(q.Signals))
	for key, raw := range q.Signals {
		var value string
		if json.Unmarshal(raw, &value) == nil {
			values[strings.ToLower(key)] = value
		}
	}
	return values
}

func (q proxyQuota) signalPlan(fallback string) string {
	plan := q.signals()["x-codex-plan-type"]
	if plan == "" {
		return fallback
	}
	return plan
}

type proxyWindowGroup struct {
	prefix, scope, label string
}

var proxyWindowGroups = [...]proxyWindowGroup{
	{prefix: "x-codex"},
	{prefix: "x-codex-bengalfox", scope: scopeSpark, label: labelSpark},
	{prefix: "x-codex-additional-gpt-5.3-codex-spark", scope: scopeSpark, label: labelSpark},
	{prefix: "x-codex-code-review", scope: scopeCodeReview, label: "Code review"},
}

func (q proxyQuota) normalize(now time.Time, model string) ([]protocol.UsageWindow, *protocol.UsageCredits, *bool, *time.Time) {
	windows := []protocol.UsageWindow{}
	observed := providerObserved(providerISOTime(q.Observed), now)
	if observed == nil {
		return windows, nil, nil, nil
	}
	values := q.signals()
	for _, group := range proxyWindowGroups {
		if group.scope == "" && model != "" {
			group.scope, group.label = codexQuotaScope(model, "")
		}
		windows = group.appendWindows(windows, values, observed)
	}
	has := values.bool("x-codex-credits-has-credits")
	unlimited := values.bool("x-codex-credits-unlimited")
	balance := numericQuotaSignal(values["x-codex-credits-balance"], math.MaxFloat64)
	return windows, knownCodexCredits(balance, unlimited, has), codexPaidCoverage(has, unlimited), observed
}

func (g proxyWindowGroup) appendWindows(windows []protocol.UsageWindow, values proxySignalMap, observed *time.Time) []protocol.UsageWindow {
	groupWindows := []protocol.UsageWindow{}
	for _, position := range []string{"primary", "secondary"} {
		groupWindows = g.appendWindow(groupWindows, values, g.prefix+"-"+position, position, observed)
	}
	before := len(groupWindows)
	groupWindows = g.appendWindow(groupWindows, values, g.prefix, "quota", observed)
	if len(groupWindows) > before && redundantProxyStatus(groupWindows[:before], groupWindows[before]) {
		groupWindows = groupWindows[:before]
	}
	for _, window := range groupWindows {
		windows = mergeProxyWindow(windows, window)
	}
	return windows
}

func (g proxyWindowGroup) appendWindow(windows []protocol.UsageWindow, values proxySignalMap, key, position string, observed *time.Time) []protocol.UsageWindow {
	used := numericQuotaSignal(values[key+"-used-percent"], 100)
	status := values.status(key, used)
	if used == nil && status == statusUnknown {
		return windows
	}
	minutes := numericQuotaSignal(values[key+"-window-minutes"], 525600)
	if minutes != nil && (*minutes < 1 || math.Trunc(*minutes) != *minutes) {
		minutes = nil
	}
	_, period := codexWindowLabel(minutes)
	return appendCodexWindow(windows, protocol.UsageWindow{
		Label: scopedCodexLabel(g.label, period), Scope: g.scope, UsedPercent: used,
		ResetsAt: values.reset(key, observed, minutes), WindowMinutes: minutes,
		Status: status, LastSeenAt: observed, Source: SourceProxy,
	}, position)
}

func redundantProxyStatus(windows []protocol.UsageWindow, extra protocol.UsageWindow) bool {
	for _, window := range windows {
		if window.Status == extra.Status || extra.Status == statusAllowed {
			return true
		}
	}
	return false
}

func mergeProxyWindow(windows []protocol.UsageWindow, candidate protocol.UsageWindow) []protocol.UsageWindow {
	for i, window := range windows {
		if window.ID != candidate.ID {
			continue
		}
		if candidate.LastSeenAt.After(*window.LastSeenAt) || candidate.LastSeenAt.Equal(*window.LastSeenAt) && (window.WindowMinutes == nil || candidate.WindowMinutes != nil) {
			windows[i] = candidate
		}
		return windows
	}
	return append(windows, candidate)
}

func (values proxySignalMap) bool(key string) *bool {
	switch strings.ToLower(strings.TrimSpace(values[key])) {
	case "true", "false":
		value := strings.EqualFold(strings.TrimSpace(values[key]), "true")
		return &value
	default:
		return nil
	}
}

func (values proxySignalMap) status(key string, used *float64) string {
	allowed := strings.ToLower(strings.TrimSpace(values[key+"-allowed"]))
	reached := values.bool(key + "-limit-reached")
	switch {
	case used != nil && *used == 100, reached != nil && *reached, allowed == "false":
		return statusExhausted
	case allowed == statusWarning, allowed == "allowed_warning":
		return statusWarning
	case used != nil, allowed == "true":
		return statusAllowed
	default:
		return statusUnknown
	}
}

func (values proxySignalMap) reset(key string, observed *time.Time, minutes *float64) *time.Time {
	reset := values[key+"-reset-at"]
	seconds := numericQuotaSignal(reset, maxEpochSecond)
	if seconds != nil && *seconds > 0 {
		return providerEpochTime(*seconds)
	}
	if absolute := providerISOTime(reset); absolute != nil {
		return absolute
	}
	after := numericQuotaSignal(values[key+"-reset-after-seconds"], 31536000)
	if after == nil || *after == 0 && minutes == nil {
		return nil
	}
	return providerEpochTime(float64(observed.Unix()) + float64(observed.Nanosecond())/1e9 + *after)
}
