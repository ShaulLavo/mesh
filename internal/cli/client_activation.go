package cli

import (
	"github.com/spf13/cobra"
)

func activateClientConfig(command *cobra.Command) error {
	if command.Name() == skillShowVerb && command.Parent() != nil && command.Parent().Name() == "skill" {
		return nil
	}
	switch command.Name() {
	case "approve-checked", "approve-fleet":
		return nil
	}
	if installsDaemon(command) {
		return nil
	}
	top := command
	for top.Parent() != nil && top.Parent().Parent() != nil {
		top = top.Parent()
	}
	switch top.Name() {
	case "hosts", agentInspectCommandName, "profile", "dashboard", "usage", "session-worker", "agent", "agent-hook", "agent-resume", "completion", "help", "version":
		return nil
	default:
		return retireClientAliases(command.Context())
	}
}
