package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/updategate"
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

func clientConfigCanRetire(ctx context.Context) (bool, error) {
	stateDir, err := paths.StateDirPath()
	if err != nil {
		return false, fmt.Errorf("locate client activation state: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("check client configuration cutover: %w", err)
	}
	if err := updategate.Check(stateDir); err != nil {
		if errors.Is(err, updategate.ErrUpdating) {
			return false, nil
		}
		return false, fmt.Errorf("check client configuration cutover: %w", err)
	}
	return true, nil
}
