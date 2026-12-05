package tui

import (
	"strings"
	"unicode"

	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/protocol"
)

const dashboardUsageCapacity = 12

type dashboardUsage struct {
	accounts []dashboardUsageAccount
	notices  []string
	total    int
}

type dashboardUsageAccount struct {
	protocol.UsageAccount
	first        bool
	extraWindows int
}

type dashboardUsageGroup struct {
	accounts []protocol.UsageAccount
}

// Group and bound once on publication; clock frames never visit hidden observations.
func projectDashboardUsage(snapshot *protocol.UsageReport) dashboardUsage {
	result := dashboardUsage{total: len(snapshot.Accounts)}
	for _, source := range snapshot.Sources {
		if notice := cli.UsageSourceNotice(source); notice != "" {
			result.notices = append(result.notices, dashboardUsageTitle(notice))
		}
	}
	groups := []dashboardUsageGroup{}
	positions := make(map[string]int)
	for _, account := range snapshot.Accounts {
		position, found := positions[account.Provider]
		if !found {
			position = len(groups)
			positions[account.Provider] = position
			groups = append(groups, dashboardUsageGroup{})
		}
		groups[position].accounts = append(groups[position].accounts, account)
	}
	for _, group := range groups {
		for index, account := range group.accounts {
			if len(result.accounts) == dashboardUsageCapacity {
				return result
			}
			result.accounts = append(result.accounts, projectUsageAccount(account, index == 0))
		}
	}
	return result
}

func projectUsageAccount(account protocol.UsageAccount, first bool) dashboardUsageAccount {
	result := dashboardUsageAccount{UsageAccount: account, first: first}
	result.Windows = nil
	limit := 2
	if account.Provider == "antigravity" {
		limit = 4
	}
	for _, window := range account.Windows {
		label := dashboardUsageWindowLabel(account, window)
		if label == "" || !usageWindowHasReading(window) {
			continue
		}
		if len(result.Windows) == limit {
			result.extraWindows++
			continue
		}
		window.Label = label
		result.Windows = append(result.Windows, window)
	}
	return result
}

func dashboardUsageWindowLabel(account protocol.UsageAccount, window protocol.UsageWindow) string {
	if account.Provider == "antigravity" {
		return antigravityWindowLabel(window.ID)
	}
	if window.Scope == "" && usageAccountWindow(window.ID) {
		return usageWindowLabel(window.ID)
	}
	return ""
}

func antigravityWindowLabel(id string) string {
	switch id {
	case "gemini-5h":
		return "5h Gemini"
	case "gemini-weekly":
		return "Week Gemini"
	case "3p-5h":
		return "5h third-party"
	case "3p-weekly":
		return "Week third-party"
	default:
		return ""
	}
}

func dashboardUsageTitle(value string) string {
	runes := []rune(value)
	if len(runes) == 0 {
		return value
	}
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func usagePlan(value string) string {
	if len(value) == 0 {
		return value
	}
	return dashboardUsageTitle(strings.ToLower(value))
}

func usageAccountWindow(id string) bool {
	switch id {
	case "five_hour", "session", "weekly", "seven_day":
		return true
	default:
		return false
	}
}

func usageWindowLabel(id string) string {
	switch id {
	case "five_hour", "session":
		return "5-hour"
	default:
		return "Weekly"
	}
}
