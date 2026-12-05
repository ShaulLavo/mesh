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
	for _, window := range account.Windows {
		if !usageWindowHasReading(window) || window.Scope != "" || !usageAccountWindow(window.ID) {
			continue
		}
		if len(result.Windows) == 2 {
			result.extraWindows++
			continue
		}
		window.Label = usageWindowLabel(window.ID)
		result.Windows = append(result.Windows, window)
	}
	return result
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
