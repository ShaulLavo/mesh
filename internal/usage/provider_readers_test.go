package usage

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	unchanged, _, err := providerFile(t.Context(), path, true, maxProviderFile)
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

func TestProxyReaderReadsOnlyLoopbackQuotaCache(t *testing.T) {
	now := testProviderTime()
	const fixture = `{
		"observed_at":"2026-12-05T11:59:00Z",
		"files":[
			{"provider":"claude","id":"unused"},
			{"provider":"codex","id":"/private/fixture-identity.json","status":"active",
			 "id_token":{"chatgpt_account_id":"fixture-identity","chatgpt_user_id":"fixture-user","plan_type":"pro"},
			 "email":"private@example.test","unavailable":true,
			 "quota":{"observed_at":"2026-12-05T11:50:00Z","signals":{
				"X-Codex-Primary-Used-Percent":"0","X-Codex-Primary-Window-Minutes":"10080",
				"X-Codex-Primary-Reset-After-Seconds":"1200","X-Codex-Secondary-Allowed":"false",
				"X-Codex-Credits-Has-Credits":"false","X-Codex-Credits-Unlimited":"false","X-Codex-Credits-Balance":"0",
				"Fixture-secret":"/private/path"}},
			 "model_quotas":{"gpt-5":{"observed_at":"2026-12-05T11:51:00Z","signals":{
			   "X-Codex-Primary-Used-Percent":"20","X-Codex-Primary-Window-Minutes":"10080"}}},
			 "cooldowns":[{"scope":"credential","reason":"quota","observed_at":"2026-12-05T11:55:00Z","remaining_seconds":600}]}
		]}`
	key := writeProviderFixture(t, "", "fixture-secret\n")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.Method != http.MethodGet || req.URL.RequestURI() != proxyManagementPath || req.Header.Get("Authorization") != "Bearer fixture-secret" {
			t.Error("unexpected management exchange")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, fixture)
	}))
	t.Cleanup(server.Close)
	source := newCodexProxySource(proxyUsageURL(server.URL), key, nil, func() time.Time { return now })
	if _, err := source.Identity(t.Context()); err != nil || calls.Load() != 0 {
		t.Fatalf("proxy identity read made a network request: %v", err)
	}
	rows, err := source.Read(t.Context())
	assertProviderRows(t, rows, err)
	if calls.Load() != 1 {
		t.Fatal("proxy read did not perform exactly one GET")
	}
	assertProxyReading(t, rows[0])
	now = now.Add(time.Minute)
	rows, err = source.Read(t.Context())
	assertProviderRows(t, rows, err)
	assertProxyReading(t, rows[0])
}

func assertProxyReading(t *testing.T, row protocol.UsageAccount) {
	t.Helper()
	if row.ID != (codexLogin{accountID: "fixture-identity", userID: "fixture-user"}).identity() || row.Native ||
		row.State != "cooldown" || row.Routing.LastServedAt != nil || row.Routing.Active == nil || *row.Routing.Active ||
		row.PaidCredits == nil || *row.PaidCredits || row.Cooldown == nil || row.Cooldown.Reason != "quota" ||
		row.Cooldown.Until.Format(time.RFC3339) != "2026-12-05T12:05:00Z" || len(row.Windows) != 3 {
		t.Fatal("proxy account lost quota identity or observed routing")
	}
	cases := map[string]bool{"weekly": false, "secondary": false, "model": false}
	for _, window := range row.Windows {
		switch {
		case window.ID == "weekly":
			cases["weekly"] = window.UsedPercent != nil && *window.UsedPercent == 0 &&
				window.ResetsAt != nil && window.ResetsAt.Format(time.RFC3339) == "2026-12-05T12:10:00Z"
		case window.ID == "secondary":
			cases["secondary"] = window.UsedPercent == nil && window.Status == "exhausted"
		case window.Scope != "":
			cases["model"] = window.UsedPercent != nil && *window.UsedPercent == 20 && window.ID != "weekly"
		}
	}
	for key, found := range cases {
		if !found {
			t.Fatalf("proxy lost %s observation", key)
		}
	}
}

func TestProxyReaderNeverFollowsRedirectOrUsesNonLoopbackOrigin(t *testing.T) {
	key := writeProviderFixture(t, "", "fixture-secret")
	var redirected atomic.Int32
	next := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	t.Cleanup(next.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, next.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	if _, err := NewCodexProxySource(server.URL, key).Read(t.Context()); !errors.Is(err, errProviderRequest) || redirected.Load() != 0 {
		t.Fatalf("proxy GET followed a redirect: %v", err)
	}
	for _, origin := range []string{"https://example.test", "http://localhost.example.test", "http://127.0.0.1/unexpected", "http://user@localhost", "http://[::1]?x=1"} {
		source := NewCodexProxySource(origin, key)
		if _, err := source.Read(t.Context()); !errors.Is(err, errProviderState) {
			t.Errorf("invalid management origin did not fail closed: %v", err)
		}
	}
}
