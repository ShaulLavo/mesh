package usage

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

type providerTransport func(*http.Request) (*http.Response, error)

func (fn providerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func providerReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func writeProviderFixture(t *testing.T, path, data string) string {
	t.Helper()
	if path == "" {
		path = filepath.Join(t.TempDir(), "source.json")
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testProviderTime() time.Time {
	return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
}

func assertProviderRows(t *testing.T, rows []protocol.UsageAccount, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d accounts, want 1", len(rows))
	}
	if err := protocol.ValidateUsageAccounts(rows); err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"fixture-secret", "fixture-identity", "fixture-user", "private@example.test"} {
		if bytes.Contains(wire, []byte(forbidden)) {
			t.Fatal("provider input identity or secret reached the report")
		}
	}
}

func TestClaudeReaderUsesMatchedObservationsOnly(t *testing.T) {
	const fixture = `{
		"oauthAccount":{"accountUuid":"fixture-identity","organizationType":"claude_max","emailAddress":"private@example.test"},
		"cachedUsageUtilization":{"accountUuid":"fixture-identity","fetchedAtMs":1700000000125,"utilization":{
			"five_hour":{"utilization":0,"resets_at":null},
			"seven_day":{"utilization":100,"resets_at":"2023-11-20T00:00:00+02:00"},
			"seven_day_opus":{"utilization":101,"resets_at":null},
			"seven_day_sonnet":{"utilization":64,"resets_at":null},
			"extra_usage":{"is_enabled":true,"utilization":18.5},
			"fixture-secret":{"utilization":90,"resets_at":null}
		}}
	}`
	path := writeProviderFixture(t, "", fixture)
	source := NewClaudeSource(path)
	identity, err := source.Identity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rows, err := source.Read(t.Context())
	assertProviderRows(t, rows, err)
	got := rows[0]
	if got.ID != identity || got.Plan != "Max" || got.LastSeenAt.UnixMilli() != 1700000000125 || len(got.Windows) != 4 {
		t.Fatal("Claude account did not preserve the observation")
	}
	if *got.Windows[0].UsedPercent != 0 || got.Windows[0].ResetsAt != nil || got.Windows[1].Status != "warning" ||
		got.Windows[1].ResetsAt.Format(time.RFC3339) != "2023-11-19T22:00:00Z" || got.Windows[2].Scope != "sonnet" {
		t.Fatal("Claude meters lost a known zero, reset, overage, or model scope")
	}

	writeProviderFixture(t, path, strings.Replace(fixture, `"accountUuid":"fixture-identity"`, `"accountUuid":"next-login"`, 1))
	rows, err = source.Read(t.Context())
	assertProviderRows(t, rows, err)
	if rows[0].ID == identity || rows[0].LastSeenAt != nil || len(rows[0].Windows) != 0 || rows[0].State != "no-data" {
		t.Fatal("Claude accepted a cached reading from the previous login")
	}
}

func codexAuthFixture(user string, expires time.Time) (string, string) {
	claims := fmt.Sprintf(`{"exp":%d,"https://api.openai.com/auth":{"chatgpt_account_id":"fixture-identity","chatgpt_user_id":%q,"chatgpt_plan_type":"pro","chatgpt_subscription_active_until":"2027-01-01T00:00:00Z"}}`, expires.Unix(), user)
	token := "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".c2ln"
	return fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"refresh_token":"fixture-secret","id_token":"unused-token","account_id":"fixture-identity"}}`, token), token
}

func TestCodexReaderMakesOneFixedOriginRead(t *testing.T) {
	now := testProviderTime()
	auth, token := codexAuthFixture("fixture-user", now.Add(time.Hour))
	path := writeProviderFixture(t, "", auth)
	var calls int
	source := newCodexSource(path, providerTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet || req.URL.String() != codexUsageURL || req.Body != nil ||
			req.Header.Get("Authorization") != "Bearer "+token || req.Header.Get("ChatGPT-Account-ID") != "fixture-identity" {
			t.Fatal("unexpected provider exchange")
		}
		return providerReply(200, `{
			"account_id":"fixture-identity","user_id":"fixture-user","plan_type":"promax",
			"rate_limit":{"limit_reached":false,
				"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":1796470000},
				"secondary_window":{"used_percent":91,"limit_window_seconds":604800,"reset_at":1796970000}},
			"credits":{"has_credits":true,"unlimited":false,"balance":"11.25"},
			"additional_rate_limits":[{"limit_name":"private@example.test","metered_feature":"bengalfox",
				"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}}}],
			"rate_limit_reset_credits":{"available_count":0,"credits":[{"id":"fixture-secret"}]}
		}`), nil
	}), func() time.Time { return now })
	identity, err := source.Identity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rows, err := source.Read(t.Context())
	assertProviderRows(t, rows, err)
	if calls != 1 {
		t.Fatalf("requested provider %d times", calls)
	}
	assertNativeCodexQuota(t, rows[0], identity)
	unchanged, err := providerFile(t.Context(), path, true, maxProviderFile)
	if err != nil || string(unchanged) != auth {
		t.Fatal("usage changed the login file")
	}
	next, _ := codexAuthFixture("another-user", now.Add(time.Hour))
	writeProviderFixture(t, path, next)
	changed, err := source.Identity(t.Context())
	if err != nil || changed == identity || calls != 1 {
		t.Fatal("a same-path user switch was not detected locally")
	}
}

func assertNativeCodexQuota(t *testing.T, row protocol.UsageAccount, identity string) {
	t.Helper()
	if !row.Native || row.ID != identity || row.Plan != "promax" ||
		row.LimitReached == nil || *row.LimitReached || row.PaidCredits == nil || !*row.PaidCredits ||
		row.Credits == nil || row.Credits.Balance != 11.25 || row.ResetCreditsAvailable == nil || *row.ResetCreditsAvailable != 0 ||
		row.SubscriptionUntil == nil || len(row.Windows) != 3 {
		t.Fatal("native account lost its capacity inputs")
	}
	session, weekly, model := row.Windows[0], row.Windows[1], row.Windows[2]
	if session.ID != "five_hour" || *session.UsedPercent != 0 || weekly.ID != "weekly" || *weekly.UsedPercent != 91 ||
		model.ID != "spark:five_hour" || model.Scope != "spark" || model.Status != "exhausted" {
		t.Fatal("Codex misclassified allowance periods or model scope")
	}
}

func TestCodexReaderRejectsUnsafeOrUnreadableResponses(t *testing.T) {
	tests := []struct {
		name string
		code int
		body string
		want error
	}{
		{"redirect", 302, "fixture-secret", errProviderRequest},
		{"unauthorized", 401, "fixture-secret", ErrNeedsLogin},
		{"blocked", 403, "fixture-secret", errProviderRequest},
		{"mismatched workspace", 200, `{"account_id":"another-workspace"}`, errProviderIdentity},
		{"mismatched user", 200, `{"user_id":"another-user"}`, errProviderIdentity},
		{"empty response", 200, `{}`, errProviderPayload},
		{"oversize", 200, strings.Repeat(" ", maxProviderBody+1), errProviderPayload},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertCodexFailure(t, tt.code, tt.body, tt.want)
		})
	}
}

func assertCodexFailure(t *testing.T, code int, body string, want error) {
	t.Helper()
	now := testProviderTime()
	auth, _ := codexAuthFixture("fixture-user", now.Add(time.Hour))
	path := writeProviderFixture(t, "", auth)
	var calls int
	source := newCodexSource(path, providerTransport(func(*http.Request) (*http.Response, error) {
		calls++
		reply := providerReply(code, body)
		reply.Header.Set("Location", "https://example.test")
		return reply, nil
	}), func() time.Time { return now })
	rows, err := source.Read(t.Context())
	if !errors.Is(err, want) || len(rows) != 0 || calls != 1 {
		t.Fatalf("provider response was accepted or retried: calls=%d, err=%v", calls, err)
	}
}

func TestCodexReaderDoesNotSubmitExpiredAccessToken(t *testing.T) {
	now := testProviderTime()
	auth, _ := codexAuthFixture("fixture-user", now.Add(-time.Hour))
	source := newCodexSource(writeProviderFixture(t, "", auth), providerTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("expired access token was sent")
		return nil, errProviderRequest
	}), func() time.Time { return now })
	if _, err := source.Read(t.Context()); !errors.Is(err, ErrNeedsLogin) {
		t.Fatalf("expired access token: %v", err)
	}
}

func TestCodexReaderPreservesStatusOnlyAndNullableCredits(t *testing.T) {
	var payload codexQuotaPayload
	if err := decodeProviderJSON([]byte(`{"credits":{"has_credits":true,"balance":null,"unlimited":false},"rate_limit":{"allowed":false}}`), &payload); err != nil {
		t.Fatal(err)
	}
	row := payload.normalize(codexLogin{accountID: "account", userID: "user"}, testProviderTime())
	if row.LimitReached != nil || row.Credits != nil || row.PaidCredits == nil || !*row.PaidCredits ||
		len(row.Windows) != 1 || row.Windows[0].UsedPercent != nil || row.Windows[0].Status != "warning" {
		t.Fatal("status-only quota or nullable credits were collapsed")
	}
}

func TestCodexWarmCacheChecksAccessTokenExpiry(t *testing.T) {
	now := testProviderTime()
	auth, _ := codexAuthFixture("fixture-user", now.Add(time.Minute))
	calls := 0
	source := newCodexSource(writeProviderFixture(t, "", auth), providerTransport(func(_ *http.Request) (*http.Response, error) {
		calls++
		return providerReply(http.StatusOK, `{"account_id":"fixture-identity","rate_limit":{"primary_window":{"used_percent":22,"limit_window_seconds":18000}}}`), nil
	}), func() time.Time { return now })
	store := newStore(t.Context(), "collector", filepath.Join(t.TempDir(), "usage-cache.json"), []Source{source}, func() time.Time { return now })
	t.Cleanup(store.Close)
	report := readReport(t.Context(), t, store)
	if len(report.Accounts) != 1 || report.Sources[0].Status != "available" {
		t.Fatalf("fixture did not get a reading: %+v", report)
	}
	now = now.Add(time.Minute)
	report = readReport(t.Context(), t, store)
	if len(report.Accounts) != 0 || report.Sources[0].Status != resultNeedsLogin || calls != 1 {
		t.Fatalf("warm read reused an expired login or called the provider: %+v", report)
	}
}
