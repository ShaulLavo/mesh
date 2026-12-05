package usage

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

const antigravityTestReport = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
	{"name":"fixture-private-label","buckets":[{"id":"gemini-weekly","remaining_fraction":0,"reset_time":"2026-12-08T13:00:00+02:00"},
	{"id":"gemini-5h","remaining_fraction":1},{"id":"unrecognized-private-bucket","remaining_fraction":0.5}]},
	{"buckets":[{"id":"3p-5h","remaining_fraction":"invalid-private-value","reset_time":42},
	{"id":"3p-weekly","remaining_fraction":0.75}]}
]}}}`

func TestAntigravityQuotaNormalizesKnownWindows(t *testing.T) {
	now := testProviderTime()
	accounts, err := antigravityQuota([]byte(antigravityTestReport), now)
	assertProviderRows(t, accounts, err)
	account := accounts[0]
	if account.ID != SourceAntigravity || account.Provider != providerAntigravity || len(account.Windows) != 4 {
		t.Fatalf("unexpected Antigravity account shape: %+v", account)
	}
	weekly := account.Windows[1]
	if weekly.ID != "gemini-weekly" || weekly.Status != statusExhausted || weekly.ResetsAt == nil || !weekly.ResetsAt.Equal(time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)) {
		t.Fatalf("weekly window lost its explicit exhausted state or reset: %+v", weekly)
	}
	assertAntigravityPercent(t, account.Windows[0], now, 0)
	assertAntigravityPercent(t, weekly, now, 100)
	assertAntigravityPercent(t, account.Windows[3], now, 25)
	malformed := account.Windows[2]
	if malformed.Status != statusUnknown || malformed.UsedPercent != nil || malformed.ResetsAt != nil || malformed.LastSeenAt != nil {
		t.Fatalf("malformed bucket became useful or fresh: %+v", malformed)
	}
	wire, err := json.Marshal(account)
	if err != nil || strings.Contains(string(wire), "private") {
		t.Fatal("fixture provider content leaked into normalized quota")
	}
}

func assertAntigravityPercent(t *testing.T, window protocol.UsageWindow, now time.Time, used float64) {
	t.Helper()
	if window.UsedPercent == nil || *window.UsedPercent != used || window.LastSeenAt == nil || !window.LastSeenAt.Equal(now) {
		t.Fatalf("window lost its observation: %+v", window)
	}
}

func antigravityTestBuckets(buckets string) string {
	return `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"buckets":[` + buckets + `]}]}}}`
}

func TestAntigravityQuotaDoesNotInventMissingWindows(t *testing.T) {
	const partial = `{"id":"gemini-5h","remaining_fraction":0.5},{"id":"3p-weekly","remaining_fraction":1,"disabled":true}`
	accounts, err := antigravityQuota([]byte(antigravityTestBuckets(partial)), testProviderTime())
	assertProviderRows(t, accounts, err)
	if windows := accounts[0].Windows; len(windows) != 1 || windows[0].ID != "gemini-5h" {
		t.Fatalf("partial report invented a reading: %+v", windows)
	}
}

func TestAntigravityQuotaRequiresSuccessfulUsageEvidence(t *testing.T) {
	const bucket = `{"id":"gemini-5h","remaining_fraction":0}`
	report := antigravityTestBuckets(bucket)
	for name, data := range map[string]string{
		"wrong command": strings.Replace(report, `"name":"usage"`, `"name":"login"`, 1),
		"failed":        strings.Replace(report, "SUCCESS", "ERROR", 1),
		"empty":         antigravityTestBuckets(""),
		"no evidence":   antigravityTestBuckets(`{"id":"gemini-5h","remaining_fraction":1.2}`),
		"duplicate":     antigravityTestBuckets(bucket + "," + bucket),
		"trailing":      report + "{}",
	} {
		t.Run(name, func(t *testing.T) {
			accounts, err := antigravityQuota([]byte(data), testProviderTime())
			if !errors.Is(err, errProviderPayload) || len(accounts) != 0 {
				t.Fatalf("invalid report accepted: %v", err)
			}
		})
	}
}
