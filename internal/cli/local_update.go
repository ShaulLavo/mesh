package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	meshdaemon "github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
)

func localUpdateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: "Check for a signed update on this machine",
		Args:  cobra.NoArgs,
		RunE:  requestLocalUpdate,
	}
}

func requestLocalUpdate(cmd *cobra.Command, _ []string) error {
	state, err := paths.StateDir()
	if err != nil {
		return fmt.Errorf("locate Mesh daemon: %w", err)
	}
	id, err := newDaemonRequestID()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
	defer cancel()
	response, err := daemonControlRequest(ctx, meshdaemon.SocketPath(state), protocol.Control{Type: protocol.TypeUpdateCheck, RequestID: id})
	if err != nil {
		return err
	}
	switch response.Type {
	case protocol.TypeError:
		return daemonResponseError("update", response.Message, response.ErrorCode)
	case protocol.TypeUpdateScheduled:
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "Mesh will check for an update.")
		if err != nil {
			return fmt.Errorf("report the scheduled update: %w", err)
		}
		return nil
	default:
		return errors.New("daemon returned an unexpected update response")
	}
}
