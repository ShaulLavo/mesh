package mcp

import (
	"fmt"
	"strings"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session"
)

const (
	minTimeoutMS     = 100
	maxHostListMS    = 30000
	maxTimeoutMS     = 60000
	defaultHostMS    = 2000
	defaultOpMS      = 5000
	defaultRunMS     = 10000
	defaultPageLimit = 100
	maxPageLimit     = 500
	defaultRunOutput = 16384
	maxRunOutput     = 256 << 10
)

// HostsInput defines the typed arguments for mesh_hosts.
type HostsInput struct {
	Cached    bool `json:"cached,omitempty" jsonschema:"Read local files and cached observations without dialing hosts."`
	TimeoutMS *int `json:"timeout_ms,omitempty" jsonschema:"Hard deadline in milliseconds (100 to 30000, default 2000)."`
}

// SessionsInput defines the typed arguments for mesh_sessions.
type SessionsInput struct {
	Host      string `json:"host" jsonschema:"Machine name or exact host ID."`
	All       bool   `json:"all,omitempty" jsonschema:"Include exited and interrupted sessions."`
	Detail    bool   `json:"detail,omitempty" jsonschema:"Include launch command and working directory."`
	Limit     *int   `json:"limit,omitempty" jsonschema:"Maximum sessions to return (1 to 500, default 100)."`
	Page      string `json:"page,omitempty" jsonschema:"Opaque nextPage cursor from this host."`
	TimeoutMS *int   `json:"timeout_ms,omitempty" jsonschema:"Hard deadline in milliseconds (100 to 60000, default 5000)."`
}

// RunInput defines the typed arguments for mesh_run.
type RunInput struct {
	Context     string            `json:"context" jsonschema:"Opaque context handle (mc1.<hostId>.<contextId>)."`
	Command     *string           `json:"command,omitempty" jsonschema:"Shell command string (mutually exclusive with argv; refused when context shell is none)."`
	Argv        *[]string         `json:"argv,omitempty" jsonschema:"Direct executable and arguments, resolved in the run's PATH (mutually exclusive with command)."`
	Cwd         string            `json:"cwd,omitempty" jsonschema:"Optional absolute or context-relative working directory for this run only."`
	Env         map[string]string `json:"env,omitempty" jsonschema:"Optional per-run environment overlay."`
	TimeoutMS   *int              `json:"timeout_ms,omitempty" jsonschema:"Deadline in milliseconds after which the command is stopped (100 to 60000, default 10000)."`
	OutputBytes *int              `json:"output_bytes,omitempty" jsonschema:"Maximum stdout and stderr bytes each to include in the result (1 to 262144, default 16384)."`
}

// JobsInput defines the typed arguments for mesh_jobs.
type JobsInput struct {
	Host      string `json:"host,omitempty" jsonschema:"Machine name or exact host ID (implied when context is set)."`
	Context   string `json:"context,omitempty" jsonschema:"Optional opaque context handle (mc1.<hostId>.<contextId>) to filter jobs to one context."`
	All       bool   `json:"all,omitempty" jsonschema:"Include exited and interrupted jobs."`
	Limit     *int   `json:"limit,omitempty" jsonschema:"Maximum jobs to return (1 to 500, default 100)."`
	Page      string `json:"page,omitempty" jsonschema:"Opaque nextPage cursor from this host."`
	TimeoutMS *int   `json:"timeout_ms,omitempty" jsonschema:"Hard deadline in milliseconds (100 to 60000, default 5000)."`
}

func parseHostsRequest(in HostsInput) (ListHostsRequest, error) {
	timeout, err := parseTimeout(in.TimeoutMS, defaultHostMS, maxHostListMS)
	if err != nil {
		return ListHostsRequest{}, err
	}
	return ListHostsRequest{Cached: in.Cached, Timeout: timeout}, nil
}

func parseSessionsRequest(in SessionsInput) (ListSessionsRequest, error) {
	host, err := requireNonEmpty(in.Host, "host")
	if err != nil {
		return ListSessionsRequest{}, err
	}
	limit, err := parseLimit(in.Limit)
	if err != nil {
		return ListSessionsRequest{}, err
	}
	timeout, err := parseTimeout(in.TimeoutMS, defaultOpMS, maxTimeoutMS)
	if err != nil {
		return ListSessionsRequest{}, err
	}
	return ListSessionsRequest{
		Host:    host,
		All:     in.All,
		Detail:  in.Detail,
		Limit:   limit,
		Page:    in.Page,
		Timeout: timeout,
	}, nil
}

func parseRunRequest(in RunInput) (RunRequest, error) {
	ref, err := ParseContextHandle(in.Context)
	if err != nil {
		return RunRequest{}, err
	}
	command, argv, err := parseRunCommand(in.Command, in.Argv)
	if err != nil {
		return RunRequest{}, err
	}
	if err := parseEnvMap(in.Env); err != nil {
		return RunRequest{}, err
	}
	timeout, err := parseTimeout(in.TimeoutMS, defaultRunMS, maxTimeoutMS)
	if err != nil {
		return RunRequest{}, err
	}
	outputBytes, err := parseRunOutputBytes(in.OutputBytes)
	if err != nil {
		return RunRequest{}, err
	}
	req := RunRequest{
		Context:     ref,
		Command:     command,
		Argv:        argv,
		Cwd:         in.Cwd,
		Env:         in.Env,
		TimeoutMS:   int(timeout.Milliseconds()),
		OutputBytes: outputBytes,
	}
	if err := validateRunEncodedSize(req); err != nil {
		return RunRequest{}, err
	}
	return req, nil
}

func parseJobsRequest(in JobsInput) (ListJobsRequest, error) {
	ctxRef, err := parseOptionalContext(in.Context)
	if err != nil {
		return ListJobsRequest{}, err
	}
	host, err := resolveJobsHost(in.Host, ctxRef)
	if err != nil {
		return ListJobsRequest{}, err
	}
	limit, err := parseLimit(in.Limit)
	if err != nil {
		return ListJobsRequest{}, err
	}
	timeout, err := parseTimeout(in.TimeoutMS, defaultOpMS, maxTimeoutMS)
	if err != nil {
		return ListJobsRequest{}, err
	}
	return ListJobsRequest{
		Host:    host,
		Context: ctxRef,
		All:     in.All,
		Limit:   limit,
		Page:    in.Page,
		Timeout: timeout,
	}, nil
}

func resolveJobsHost(host string, ctxRef *ContextRef) (string, error) {
	if ctxRef != nil {
		if host != "" && host != ctxRef.HostID {
			return "", fmt.Errorf("host names a different host than context handle")
		}
		return ctxRef.HostID, nil
	}
	return requireNonEmpty(host, "host or context")
}

func parseOptionalContext(raw string) (*ContextRef, error) {
	if raw == "" {
		return nil, nil
	}
	ref, err := ParseContextHandle(raw)
	if err != nil {
		return nil, err
	}
	return &ref, nil
}

func parseTimeout(ms *int, defaultMS, maxMS int) (time.Duration, error) {
	if ms == nil {
		return time.Duration(defaultMS) * time.Millisecond, nil
	}
	if *ms < minTimeoutMS || *ms > maxMS {
		return 0, fmt.Errorf("timeout_ms must be between %d and %d", minTimeoutMS, maxMS)
	}
	return time.Duration(*ms) * time.Millisecond, nil
}

func parseLimit(limit *int) (int, error) {
	if limit == nil {
		return defaultPageLimit, nil
	}
	if *limit < 1 || *limit > maxPageLimit {
		return 0, fmt.Errorf("limit must be between 1 and %d", maxPageLimit)
	}
	return *limit, nil
}

func parseRunOutputBytes(value *int) (int, error) {
	if value == nil {
		return defaultRunOutput, nil
	}
	if *value < 1 || *value > maxRunOutput {
		return 0, fmt.Errorf("output_bytes must be between 1 and %d", maxRunOutput)
	}
	return *value, nil
}

func parseRunCommand(command *string, argv *[]string) (string, []string, error) {
	hasCmd := command != nil
	hasArgv := argv != nil
	if hasCmd == hasArgv {
		return "", nil, fmt.Errorf("pass exactly one of command or argv")
	}
	if hasCmd {
		if *command == "" {
			return "", nil, fmt.Errorf("command must be non-empty")
		}
		return *command, nil, nil
	}
	list := *argv
	if len(list) == 0 {
		return "", nil, fmt.Errorf("argv must be non-empty")
	}
	if len(list) > session.MaxExecutionArgs {
		return "", nil, fmt.Errorf("argv exceeds %d entries", session.MaxExecutionArgs)
	}
	if list[0] == "" {
		return "", nil, fmt.Errorf("argv[0] must be non-empty")
	}
	return "", list, nil
}

func parseEnvMap(env map[string]string) error {
	if len(env) > protocol.MaxContextEnvVars {
		return fmt.Errorf("env exceeds %d variables", protocol.MaxContextEnvVars)
	}
	size := 0
	for name, val := range env {
		if err := validateEnvName(name); err != nil {
			return err
		}
		if strings.ContainsRune(val, 0) {
			return fmt.Errorf("env[%q] must not contain NUL bytes", name)
		}
		size += len(name) + len(val) + 2
	}
	if size > protocol.MaxContextEnvBytes {
		return fmt.Errorf("env exceeds %d bytes", protocol.MaxContextEnvBytes)
	}
	return nil
}

func validateEnvName(name string) error {
	if name == "" || strings.HasPrefix(name, "MESH_") {
		return fmt.Errorf("env name %q is empty or reserved", name)
	}
	for i, ch := range name {
		if ch == '_' || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (i > 0 && ch >= '0' && ch <= '9') {
			continue
		}
		return fmt.Errorf("env name %q must match [A-Za-z_][A-Za-z0-9_]*", name)
	}
	return nil
}

func validateRunEncodedSize(req RunRequest) error {
	probe := RunControl(req)
	probe.RequestID = "00000000000000000000000000000000"
	probe.Caller = protocol.CallerCredential("mac1_0000000000000000000000000000000000000000000000000000000000000000")
	encoded, err := probe.Encode()
	if err != nil {
		return fmt.Errorf("run request cannot be encoded: %w", err)
	}
	if _, err := protocol.DecodeControl(encoded); err != nil {
		return fmt.Errorf("run request exceeds Mesh control limits or failed validation: %w", err)
	}
	return nil
}
