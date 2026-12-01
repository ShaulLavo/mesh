package cli

import (
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/shaul/mesh/internal/agentapi"
	meshmcp "github.com/shaul/mesh/internal/mcp"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/release"
	"github.com/spf13/cobra"
)

func (a *application) mcpCommand() *cobra.Command {
	var identityName string
	command := &cobra.Command{
		Use:   "mcp",
		Short: "Run Mesh's stdio MCP server",
		Long: "Run Mesh's stdio MCP server exposing mesh_hosts, mesh_sessions, mesh_run,\n" +
			"and mesh_jobs.\n\n" +
			"stdout carries only newline-delimited JSON-RPC MCP messages; diagnostics\n" +
			"and startup errors go to stderr. Pass --identity NAME to enable context-\n" +
			"scoped mesh_run and mesh_jobs; without --identity, only host, session,\n" +
			"and account-scoped discovery are enabled.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return agentapi.Usage("mcp.serve", fmt.Sprintf("mesh mcp takes no positional arguments (got %q).", args[0]))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if private, err := cmd.Flags().GetBool("privacy"); err == nil && private {
				return agentapi.Usage("mcp.serve", "Privacy mode cannot be combined with mesh mcp.")
			}
			return a.runMCPStdio(cmd, cmd.Flags().Changed("identity"), identityName)
		},
	}
	// Route Cobra help and usage text to stderr so stdout stays protocol-only.
	command.SetOut(a.dependencies.Stderr)
	command.SetErr(a.dependencies.Stderr)
	command.Flags().StringVar(&identityName, "identity", "", "local application identity created with mesh mcp identity create NAME")
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return agentapi.Usage("mcp.serve", err.Error())
	})
	command.AddCommand(a.mcpIdentityCommand())
	return command
}

func (a *application) runMCPStdio(cmd *cobra.Command, hasIdentity bool, identityName string) error {
	var caller protocol.CallerCredential
	if hasIdentity {
		if strings.TrimSpace(identityName) == "" {
			return agentapi.Usage("mcp.serve", "--identity requires a non-empty identity name.")
		}
		id, err := loadApplicationIdentity("mcp.serve", identityName)
		if err != nil {
			return err
		}
		caller = protocol.CallerCredential(id.Credential.Encode())
	}
	// Keep standard library logs off protocol stdout.
	log.SetOutput(cmd.ErrOrStderr())
	pool := newMCPHostPool(a.dependencies.DialPassive, a.dependencies.Now)
	defer pool.Close()
	controls := newMCPControls(a, pool, caller)
	logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: slog.LevelError}))
	server, err := meshmcp.NewServer(meshmcp.ServerOptions{
		Version:  release.Metadata().Version,
		Controls: controls,
		Logger:   logger,
	})
	if err != nil {
		return fmt.Errorf("initialize MCP stdio server: %w", err)
	}
	runCtx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := meshmcp.ServeStdio(runCtx, server, a.dependencies.Stdin, a.dependencies.Stdout); err != nil {
		return fmt.Errorf("serve MCP stdio: %w", err)
	}
	return nil
}
