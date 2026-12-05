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
	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/updategate"
)

const mcpCommandName = "mcp"

func main() {
	clientMain()
}

func clientMain() {
	if err := initializeDeployment(os.Args[1:]); err != nil {
		exitDeploymentFailure(os.Args[1:], err)
		return
	}

	root := cli.NewCommand(commandDependencies())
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
	case "ssh-helper", "session-worker", "agent", "agent-hook", "agent-resume", mcpCommandName, "version", "update":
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
	if agentapi.Classify(args) == "services.list" {
		return initializeCatalogDeployment(path, state)
	}
	if readOnlyDeploymentCommand(args) {
		if err := domainpolicy.InitializeReadOnlyDeployment(path, state); err != nil {
			return fmt.Errorf("initialize read-only deployment policy: %w", err)
		}
		return nil
	}
	return initializeInteractiveDeployment(args, path, state)
}

// The service list reads the catalog, so it publishes an edited domains.json
// first, except while an update owns the state directory.
func initializeCatalogDeployment(path, state string) error {
	err := updategate.Check(state)
	if errors.Is(err, updategate.ErrUpdating) {
		if err := domainpolicy.InitializeReadOnlyDeployment(path, state); err != nil {
			return fmt.Errorf("initialize deployment policy during bridge activation: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read deployment activation fence: %w", err)
	}
	if err := domainpolicy.InitializeCatalogDeployment(path, state); err != nil {
		return fmt.Errorf("initialize service catalog policy: %w", err)
	}
	return nil
}

func initializeInteractiveDeployment(args []string, path, state string) error {
	requested := deploymentRequested(args)
	if err := updategate.Check(state); err != nil {
		if !errors.Is(err, updategate.ErrUpdating) {
			return fmt.Errorf("read deployment activation fence: %w", err)
		}
		if err := domainpolicy.InitializeReadOnlyDeployment(path, state); err != nil {
			return fmt.Errorf("initialize deployment policy during bridge activation: %w", err)
		}
		return nil
	}
	var policyErr error
	if entryCommand(args) == "daemon" || requested {
		policyErr = domainpolicy.InitializeDeployment(path, state, requested)
	} else {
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
