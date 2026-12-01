package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	meshdaemon "github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/privacy"
	"github.com/spf13/cobra"
)

func installationCommandLines(copies []paths.CommandCopy, mask *privacy.Mask) []string {
	var lines []string
	for _, command := range copies {
		path := SafeTerminalText(mask.Text(command.Path))
		lines = append(lines, fmt.Sprintf("Separate Mesh command: %s. Mesh updates do not maintain this copy; shells that find it first run it.", path), "Fix: "+command.Remedy())
	}
	return lines
}

func printInstallationCommands(output io.Writer, managed string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("locate home for installation check: %w", err)
	}
	copies := paths.OtherCommands(managed, paths.CommandSearchDirs(home, os.Getenv("PATH")))
	return printCommandCopies(output, copies, nil)
}

func printCommandCopies(output io.Writer, copies []paths.CommandCopy, mask *privacy.Mask) error {
	lines := installationCommandLines(copies, mask)
	if len(lines) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(output, strings.Join(lines, "\n")); err != nil {
		return fmt.Errorf("print command paths: %w", err)
	}
	return nil
}

func installationCheckCommand() *cobra.Command {
	return &cobra.Command{
		Use: "installation-check", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			executable, err := os.Executable()
			if err != nil {
				return fmt.Errorf("locate command for installation check: %w", err)
			}
			return printInstallationCommands(cmd.OutOrStdout(), executable)
		},
	}
}

func runManagedDaemon(ctx context.Context, cfg meshdaemon.Config) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate daemon command: %w", err)
	}
	if err := os.Setenv("PATH", paths.CommandPath(executable, os.Getenv("PATH"))); err != nil {
		return fmt.Errorf("set daemon command PATH: %w", err)
	}
	err = meshdaemon.Run(ctx, cfg)
	if errors.Is(err, meshdaemon.ErrUpgradeRestart) {
		return statusError{code: meshdaemon.UpgradeRestartStatus}
	}
	if err != nil {
		return fmt.Errorf("run daemon: %w", err)
	}
	return nil
}
