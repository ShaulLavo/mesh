package usage

import (
	"encoding/json"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

const SourceAntigravity = "antigravity-cli"
const providerAntigravity = "antigravity"

type antigravityQuotaReport struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Groups []antigravityQuotaGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type antigravityQuotaGroup struct {
	Buckets []json.RawMessage `json:"buckets"`
}

type antigravityBucket struct {
	ID        string          `json:"id"`
	Fraction  json.RawMessage `json:"remaining_fraction"`
	ResetTime json.RawMessage `json:"reset_time"`
	Disabled  bool            `json:"disabled"`
}

type antigravityWindow struct {
	id, label string
	minutes   float64
}

var antigravityWindows = [...]antigravityWindow{
	{id: "gemini-5h", label: "Gemini 5-hour", minutes: 300},
	{id: "gemini-weekly", label: "Gemini weekly", minutes: 10080},
	{id: "3p-5h", label: "Third-party 5-hour", minutes: 300},
	{id: "3p-weekly", label: "Third-party weekly", minutes: 10080},
}

func antigravityQuota(data []byte, now time.Time) ([]protocol.UsageAccount, error) {
	var report antigravityQuotaReport
	if err := decodeProviderJSON(data, &report); err != nil || report.Status != "SUCCESS" || report.Command.Name != "usage" {
		return nil, errProviderPayload
	}
	buckets, err := report.recognizedBuckets()
	if err != nil {
		return nil, err
	}
	seen := now.UTC()
	windows := make([]protocol.UsageWindow, 0, len(buckets))
	observed := false
	for _, def := range antigravityWindows {
		bucket, ok := buckets[def.id]
		if !ok || bucket.Disabled {
			continue
		}
		window := def.observation(bucket, &seen)
		observed = observed || window.LastSeenAt != nil
		windows = append(windows, window)
	}
	if !observed {
		return nil, errProviderPayload
	}
	return []protocol.UsageAccount{{
		ID: SourceAntigravity, Provider: providerAntigravity, Source: SourceAntigravity,
		Label: "Local CLI", Plan: providerPlan(""), State: statusReady, CheckedAt: &seen,
		LastSeenAt: &seen, Windows: windows, Routing: protocol.UsageRouting{Mode: statusUnknown},
	}}, nil
}

func (r antigravityQuotaReport) recognizedBuckets() (map[string]antigravityBucket, error) {
	buckets := make(map[string]antigravityBucket, len(antigravityWindows))
	for _, group := range r.Command.Data.Groups {
		if err := addAntigravityBuckets(buckets, group.Buckets); err != nil {
			return nil, err
		}
	}
	return buckets, nil
}

func addAntigravityBuckets(buckets map[string]antigravityBucket, rawBuckets []json.RawMessage) error {
	for _, raw := range rawBuckets {
		var bucket antigravityBucket
		if json.Unmarshal(raw, &bucket) != nil || !antigravityWindowKnown(bucket.ID) {
			continue
		}
		if _, duplicate := buckets[bucket.ID]; duplicate {
			return errProviderPayload
		}
		buckets[bucket.ID] = bucket
	}
	return nil
}

func antigravityWindowKnown(id string) bool {
	for _, def := range antigravityWindows {
		if def.id == id {
			return true
		}
	}
	return false
}

func (def antigravityWindow) observation(bucket antigravityBucket, seen *time.Time) protocol.UsageWindow {
	minutes := def.minutes
	window := protocol.UsageWindow{
		ID: def.id, Label: def.label, Source: SourceAntigravity, WindowMinutes: &minutes,
		UsedPercent: antigravityUsedPercent(bucket.Fraction), ResetsAt: antigravityReset(bucket.ResetTime),
	}
	window.Status = providerWindowStatus(window.UsedPercent, nil)
	if window.UsedPercent != nil || window.ResetsAt != nil {
		window.LastSeenAt = seen
	}
	return window
}

func antigravityUsedPercent(raw json.RawMessage) *float64 {
	var remaining *float64
	if json.Unmarshal(raw, &remaining) != nil || remaining == nil || !providerNumber(*remaining, 1) {
		return nil
	}
	used := 100 - *remaining*100
	return &used
}

func antigravityReset(raw json.RawMessage) *time.Time {
	var reset string
	if json.Unmarshal(raw, &reset) != nil {
		return nil
	}
	return providerISOTime(reset)
}
