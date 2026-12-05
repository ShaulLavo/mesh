package usage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

const codexUsageURL = "https://chatgpt.com/backend-api/wham/usage"

type codexLogin struct {
	bearer, accountID, userID, plan string
	expiresAt, subscriptionUntil    *time.Time
}

func (login codexLogin) identity() string {
	return opaqueProviderID(providerCodex, login.accountID, login.userID)
}

type codexNativeReader struct {
	path   string
	client *http.Client
	now    func() time.Time
}

func NewCodexSource(path string) Source {
	return newCodexSource(path, nil, time.Now)
}

func newCodexSource(path string, transport http.RoundTripper, now func() time.Time) Source {
	reader := codexNativeReader{path: path, client: newProviderHTTP(transport), now: now}
	return Source{ID: SourceCodex, Provider: providerCodex, Identity: reader.identity, Read: reader.read}
}

func (r codexNativeReader) identity(ctx context.Context) (string, error) {
	login, err := r.localLogin(ctx)
	if err != nil {
		return "", err
	}
	return login.identity(), nil
}

func (r codexNativeReader) read(ctx context.Context) ([]protocol.UsageAccount, error) {
	login, err := r.localLogin(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, codexUsageURL, nil)
	if err != nil {
		return nil, errProviderRequest
	}
	req.Header.Set("Authorization", "Bearer "+login.bearer)
	req.Header.Set("ChatGPT-Account-ID", login.accountID)
	req.Header.Set("User-Agent", "codex_cli_rs")
	req.Header.Set("Accept", "application/json")
	var payload codexQuotaPayload
	if err := readProviderJSON(r.client, req, &payload); err != nil {
		return nil, err
	}
	if !payload.matches(login) {
		return nil, errProviderIdentity
	}
	account := payload.normalize(login, r.now().UTC())
	if account.State == statusNoData {
		return nil, errProviderPayload
	}
	return []protocol.UsageAccount{account}, nil
}

func (r codexNativeReader) localLogin(ctx context.Context) (codexLogin, error) {
	login, err := readCodexLogin(ctx, r.path)
	if err != nil {
		return codexLogin{}, err
	}
	if login.expiresAt != nil && !login.expiresAt.After(r.now()) {
		return codexLogin{}, ErrNeedsLogin
	}
	return login, nil
}

func readCodexLogin(ctx context.Context, path string) (codexLogin, error) {
	var config struct {
		Mode   string `json:"auth_mode"`
		Tokens struct {
			AccessToken string `json:"access_token"`
			AccountID   string `json:"account_id"`
		} `json:"tokens"`
	}
	data, err := providerFile(ctx, path, true, maxProviderFile)
	if err != nil {
		return codexLogin{}, err
	}
	if err := decodeProviderJSON(data, &config); err != nil {
		return codexLogin{}, err
	}
	if config.Tokens.AccessToken == "" || config.Tokens.AccountID == "" {
		return codexLogin{}, ErrNeedsLogin
	}
	if config.Mode != "" && config.Mode != "chatgpt" {
		return codexLogin{}, errProviderState
	}
	return parseCodexJWT(config.Tokens.AccessToken, config.Tokens.AccountID)
}

func parseCodexJWT(token, accountID string) (codexLogin, error) {
	if strings.ContainsAny(token+accountID, "\r\n\x00") {
		return codexLogin{}, errProviderState
	}
	segments := strings.SplitN(token, ".", 4)
	if len(segments) != 3 || segments[0] == "" || segments[2] == "" {
		return codexLogin{}, errProviderState
	}
	data, err := base64.RawURLEncoding.DecodeString(segments[1])
	if err != nil {
		return codexLogin{}, errProviderState
	}
	// Claims bind observations to the local login. Only the provider authenticates the bearer.
	var claims struct {
		Expires float64 `json:"exp"`
		Auth    struct {
			AccountID         string `json:"chatgpt_account_id"`
			ChatUserID        string `json:"chatgpt_user_id"`
			UserID            string `json:"user_id"`
			Plan              string `json:"chatgpt_plan_type"`
			SubscriptionUntil string `json:"chatgpt_subscription_active_until"`
		} `json:"https://api.openai.com/auth"`
	}
	if decodeProviderJSON(data, &claims) != nil {
		return codexLogin{}, errProviderState
	}
	if claims.Auth.AccountID == "" || claims.Auth.AccountID != accountID {
		return codexLogin{}, errProviderIdentity
	}
	user := claims.Auth.ChatUserID
	if user == "" {
		user = claims.Auth.UserID
	}
	if user == "" {
		return codexLogin{}, errProviderState
	}
	return codexLogin{
		bearer: token, accountID: accountID, userID: user, plan: claims.Auth.Plan,
		expiresAt: providerEpochTime(claims.Expires), subscriptionUntil: providerISOTime(claims.Auth.SubscriptionUntil),
	}, nil
}

type codexQuotaPayload struct {
	AccountID  string            `json:"account_id"`
	UserID     string            `json:"user_id"`
	Plan       string            `json:"plan_type"`
	Limit      *codexLimit       `json:"rate_limit"`
	Additional []json.RawMessage `json:"additional_rate_limits"`
	Credits    json.RawMessage   `json:"credits"`
	Resets     *struct {
		Available *int `json:"available_count"`
	} `json:"rate_limit_reset_credits"`
}

type codexLimit struct {
	Primary   json.RawMessage `json:"primary_window"`
	Secondary json.RawMessage `json:"secondary_window"`
	Allowed   *bool           `json:"allowed"`
	Reached   *bool           `json:"limit_reached"`
}

func (p codexQuotaPayload) matches(login codexLogin) bool {
	return (p.AccountID == "" || p.AccountID == login.accountID) && (p.UserID == "" || p.UserID == login.userID)
}

func (p codexQuotaPayload) normalize(login codexLogin, observed time.Time) protocol.UsageAccount {
	credits, coverage := codexQuotaCredits(p.Credits)
	plan := providerPlan(p.Plan)
	if plan == "Unknown" {
		plan = providerPlan(login.plan)
	}
	account := protocol.UsageAccount{
		ID: login.identity(), Provider: providerCodex, Label: "Local account", Native: true,
		Plan: plan, State: statusNoData, CheckedAt: &observed,
		Source: SourceCodex, Routing: protocol.UsageRouting{Mode: "single"},
		Credits: credits, PaidCredits: coverage, Windows: []protocol.UsageWindow{},
		SubscriptionUntil: login.subscriptionUntil,
	}
	if p.Resets != nil && p.Resets.Available != nil && *p.Resets.Available >= 0 {
		account.ResetCreditsAvailable = p.Resets.Available
	}
	if p.Limit != nil {
		account.LimitReached = p.Limit.Reached
		account.Windows = p.Limit.appendWindows(account.Windows, "", "", &observed, coverage)
	}
	account.Windows = appendCodexAdditional(account.Windows, p.Additional, &observed)
	if len(account.Windows) != 0 || account.LimitReached != nil || coverage != nil || credits != nil {
		account.State, account.LastSeenAt = statusReady, &observed
	}
	return account
}

func appendCodexAdditional(windows []protocol.UsageWindow, additional []json.RawMessage, observed *time.Time) []protocol.UsageWindow {
	seen := make(map[string]bool)
	for _, raw := range additional {
		var detail struct {
			Name    string      `json:"limit_name"`
			Feature string      `json:"metered_feature"`
			Limit   *codexLimit `json:"rate_limit"`
		}
		if json.Unmarshal(raw, &detail) != nil || detail.Limit == nil || detail.Feature == "" && detail.Name == "" {
			continue
		}
		scope, label := codexQuotaScope(detail.Feature, detail.Name)
		if seen[scope] {
			continue
		}
		seen[scope] = true
		windows = detail.Limit.appendWindows(windows, scope, label, observed, nil)
	}
	return windows
}

func codexQuotaScope(feature, name string) (string, string) {
	switch strings.ToLower(feature) {
	case "bengalfox", "gpt-5.3-codex-spark":
		return scopeSpark, labelSpark
	case "code_review", scopeCodeReview:
		return scopeCodeReview, "Code review"
	default:
		if feature == "" {
			feature = name
		}
		return opaqueProviderID("model", feature), "Model quota"
	}
}

func (p codexLimit) appendWindows(windows []protocol.UsageWindow, scope, label string, observed *time.Time, coverage *bool) []protocol.UsageWindow {
	start := len(windows)
	windows = appendCodexPayloadWindow(windows, p.Primary, "primary", scope, label, observed, coverage)
	windows = appendCodexPayloadWindow(windows, p.Secondary, "secondary", scope, label, observed, coverage)
	if len(windows) != start || p.Reached == nil && p.Allowed == nil {
		return windows
	}
	status := codexQuotaOutcome(p.Reached, p.Allowed, coverage)
	// An account outcome does not identify which window stopped requests.
	if status == statusUnknown {
		return windows
	}
	return appendCodexWindow(windows, protocol.UsageWindow{
		Label: scopedCodexLabel(label, "Quota"), Scope: scope, Status: status,
		LastSeenAt: observed, Source: SourceCodex,
	}, "quota")
}

func codexQuotaOutcome(reached, allowed, coverage *bool) string {
	if reached != nil && *reached || allowed != nil && !*allowed {
		if coverage != nil && *coverage {
			return statusWarning
		}
		return statusExhausted
	}
	if allowed != nil && *allowed {
		return statusAllowed
	}
	return statusUnknown
}

func appendCodexPayloadWindow(windows []protocol.UsageWindow, raw json.RawMessage, position, scope, label string, observed *time.Time, covered *bool) []protocol.UsageWindow {
	var detail struct {
		Used    *float64 `json:"used_percent"`
		Seconds *float64 `json:"limit_window_seconds"`
		Reset   *float64 `json:"reset_at"`
	}
	if json.Unmarshal(raw, &detail) != nil {
		return windows
	}
	used := providerPercent(detail.Used)
	var reset *time.Time
	if detail.Reset != nil {
		reset = providerEpochTime(*detail.Reset)
	}
	if used == nil && reset == nil {
		return windows
	}
	var minutes *float64
	if detail.Seconds != nil && *detail.Seconds > 0 && providerNumber(*detail.Seconds, 31536000) && math.Trunc(*detail.Seconds) == *detail.Seconds {
		value := *detail.Seconds / 60
		minutes = &value
	}
	_, period := codexWindowLabel(minutes)
	return appendCodexWindow(windows, protocol.UsageWindow{
		Label: scopedCodexLabel(label, period), Scope: scope, UsedPercent: used,
		ResetsAt: reset, WindowMinutes: minutes, Status: providerWindowStatus(used, covered),
		LastSeenAt: observed, Source: SourceCodex,
	}, position)
}

func scopedCodexLabel(label, period string) string {
	if label == "" {
		return period
	}
	return label + " " + period
}

func codexQuotaCredits(raw json.RawMessage) (*protocol.UsageCredits, *bool) {
	var value struct {
		HasCredits *bool           `json:"has_credits"`
		Unlimited  *bool           `json:"unlimited"`
		Balance    json.RawMessage `json:"balance"`
	}
	if json.Unmarshal(raw, &value) != nil {
		return nil, nil
	}
	balance := codexCreditBalance(value.Balance)
	return knownCodexCredits(balance, value.Unlimited, value.HasCredits), codexPaidCoverage(value.HasCredits, value.Unlimited)
}

func codexCreditBalance(raw json.RawMessage) *float64 {
	var value *float64
	if json.Unmarshal(raw, &value) == nil {
		if value != nil && providerNumber(*value, math.MaxFloat64) {
			return value
		}
		return nil
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return nil
	}
	return numericQuotaSignal(text, math.MaxFloat64)
}

func numericQuotaSignal(text string, maximum float64) *float64 {
	text = strings.TrimSpace(text)
	radix := false
	if text == "" {
		return nil
	}
	for i, char := range text {
		switch {
		case char >= '0' && char <= '9':
		case char == '.' && !radix && i > 0 && i < len(text)-1:
			radix = true
		default:
			return nil
		}
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || !providerNumber(value, maximum) {
		return nil
	}
	return &value
}

func knownCodexCredits(balance *float64, unlimited, has *bool) *protocol.UsageCredits {
	if balance == nil || unlimited == nil {
		return nil
	}
	if has != nil && !*has && !*unlimited && *balance != 0 {
		return nil
	}
	return &protocol.UsageCredits{Balance: *balance, Unlimited: *unlimited, HasCredits: has}
}

func codexPaidCoverage(has, unlimited *bool) *bool {
	switch {
	case has != nil && *has, unlimited != nil && *unlimited:
		value := true
		return &value
	case has != nil && unlimited != nil:
		value := false
		return &value
	default:
		return nil
	}
}
