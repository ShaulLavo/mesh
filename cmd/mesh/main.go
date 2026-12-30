// Command mesh runs the Mesh client, daemon, and detached session workers.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/charmbracelet/fang"
	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/release"
)

const mcpCommandName = "mcp"

func main() {
	if len(os.Args) > 1 && runInternalUpdate(os.Args[1], os.Args[2:]) {
		return
	}
	if updateFixture(os.Args[1:]) {
		return
	}
	if len(os.Args) == 3 && os.Args[1] == daemon.SSHHelperCommand && os.Args[2] == daemon.SSHActivation {
		finishAgentCommand(daemon.SSHHelperCommand, cli.RunSSHHelper(context.Background()))
		return
	}
	clientMain(commandDependencies())
}

func runInternalUpdate(command string, args []string) bool {
	switch command {
	case "update-watch":
		finishAgentCommand(command, updateWatch(args))
	case "install-locked":
		finishAgentCommand(command, installLocked(args))
	default:
		return false
	}
	return true
}

func clientMain(dependencies cli.Dependencies) {
	root := cli.NewCommand(dependencies)
	// The daemon prepares its own files when it starts. Its installer may still
	// refuse this machine, and then it must not have changed anything.
	if !root.InstallsDaemon(os.Args[1:]) {
		if err := initializeDeployment(os.Args[1:]); err != nil {
			exitDeploymentFailure(os.Args[1:], err)
			return
		}
	}

	if agentapi.Requested(os.Args[1:]) && agentapi.Classify(os.Args[1:]) != "" {
		finishEnvelopeCommand(root.ExecuteContext(context.Background()))
		return
	}
	if agentapi.Classify(os.Args[1:]) == "skill.show" {
		finishEmbeddedSkillCommand(root.ExecuteContext(context.Background()))
		return
	}
	if plainAgentCommand(os.Args[1:]) {
		finishAgentCommand(entryCommand(os.Args[1:]), root.ExecuteContext(context.Background()))
		return
	}
	options := []fang.Option{
		fang.WithNotifySignal(os.Interrupt, syscall.SIGTERM),
		fang.WithErrorHandler(func(output io.Writer, styles fang.Styles, err error) {
			if _, ok := cli.StatusCode(err); ok {
				return
			}
			cli.RenderError(output, styles, cli.PrivacyErrorForArguments(err, os.Args[1:]))
		}),
	}
	// Without this a tagged build reports itself as built from source.
	if version := release.Metadata().Version; version != "" {
		options = append(options, fang.WithVersion(version))
	}
	err := fang.Execute(context.Background(), root.Command, options...)
	if err == nil {
		return
	}
	if status, ok := cli.StatusCode(err); ok {
		os.Exit(status)
	}
	var failure *agentapi.Failure
	if errors.As(err, &failure) {
		os.Exit(failure.Exit)
	}
	os.Exit(1)
}

func finishEnvelopeCommand(err error) {
	if err == nil {
		return
	}
	if status, ok := cli.StatusCode(err); ok {
		os.Exit(status)
	}
	_, _ = fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

func exitDeploymentFailure(args []string, err error) {
	if agentapi.Requested(args) && agentapi.Classify(args) != "" {
		finishEnvelopeCommand(cli.WriteAgentFailure(os.Stdout, args, err))
		return
	}
	_, _ = fmt.Fprintln(os.Stderr, err)
	if entryCommand(args) == mcpCommandName {
		os.Exit(2)
	}
	os.Exit(1)
}

func plainAgentCommand(arguments []string) bool {
	if len(arguments) == 0 {
		return false
	}
	if entryCommand(arguments) == mcpCommandName {
		return true
	}
	switch arguments[0] {
	// session-worker sets its own signal policy; Fang's NotifyContext would
	// silently decide which signals end a session.
	case "session-worker", "agent", "agent-hook", "agent-resume", mcpCommandName, "version", "update":
		return true
	default:
		return false
	}
}

func finishAgentCommand(name string, err error) {
	err = cli.PrivacyErrorForArguments(err, os.Args[1:])
	if err == nil || name == "agent-hook" {
		return
	}
	if status, ok := cli.StatusCode(err); ok {
		os.Exit(status)
	}
	_, _ = fmt.Fprintln(os.Stderr, err)
	var failure *agentapi.Failure
	if errors.As(err, &failure) && failure.Exit != 0 {
		os.Exit(failure.Exit)
	}
	if name == mcpCommandName {
		os.Exit(2)
	}
	os.Exit(1)
}

func entryCommand(args []string) string {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if args[0] == "--leave-key" {
			if len(args) < 2 {
				return ""
			}
			args = args[2:]
			continue
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func namingCommand(args []string) bool {
	command := entryCommand(args)
	return command != "device" && (command == mcpCommandName || !plainAgentCommand([]string{command}))
}

func deploymentRequested(args []string) bool {
	switch entryCommand(args) {
	case "app", "serve", "unserve", "private-names":
		return true
	case "daemon":
		return daemonRequestsDeployment(args)
	}
	return false
}

func readOnlyDeploymentCommand(args []string) bool {
	return agentapi.Classify(args) != "" || entryCommand(args) == mcpCommandName
}

func initializeDeployment(args []string) error {
	if agentapi.Classify(args) == "skill.show" || !namingCommand(args) {
		return nil
	}
	config, err := cli.ConfigPath()
	if err != nil {
		return fmt.Errorf("deployment configuration: %w", err)
	}
	state, err := paths.StateDirPath()
	if err != nil {
		return fmt.Errorf("deployment state: %w", err)
	}
	path := filepath.Join(filepath.Dir(config), "domains.json")
	if readOnlyDeploymentCommand(args) {
		if err := domainpolicy.InitializeReadOnlyDeployment(path, state); err != nil {
			return fmt.Errorf("initialize read-only deployment policy: %w", err)
		}
		return nil
	}
	return initializeInteractiveDeployment(args, path, state)
}

func initializeInteractiveDeployment(args []string, path, state string) error {
	requested := deploymentRequested(args)
	var policyErr error
	switch {
	case entryCommand(args) == "daemon":
		policyErr = domainpolicy.InitializeDaemonDeployment(path, state, requested)
	case requested:
		policyErr = domainpolicy.InitializeDeployment(path, state, requested)
	default:
		policyErr = domainpolicy.InitializeReadOnlyDeployment(path, state)
	}
	if policyErr != nil {
		return fmt.Errorf("initialize deployment policy: %w", policyErr)
	}
	return nil
}

func daemonRequestsDeployment(args []string) bool {
	for _, arg := range args {
		name, _, _ := strings.Cut(arg, "=")
		if deploymentFlag(name) {
			return true
		}
	}
	return false
}
func deploymentFlag(name string) bool {
	switch name {
	case "--https-port", "--private-names-config", "--app-registry-config", "--app-registry-target":
		return true
	default:
		return false
	}
}

func finishEmbeddedSkillCommand(err error) {
	var failure *agentapi.Failure
	if errors.As(err, &failure) {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(failure.Exit)
	}
	finishAgentCommand("skill", err)
}
