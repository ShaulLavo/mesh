package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/shaul/mesh/internal/agentapi"
)

// ServerOptions configures Mesh's stdio MCP server.
type ServerOptions struct {
	Version  string
	Controls Controls
	Logger   *slog.Logger
}

// NewServer creates the pinned Go SDK MCP server with Mesh's typed tools.
func NewServer(opts ServerOptions) (*sdkmcp.Server, error) {
	if opts.Controls == nil {
		return nil, errors.New("mcp: controls are required")
	}
	version := opts.Version
	if version == "" {
		version = "dev"
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	server := sdkmcp.NewServer(
		&sdkmcp.Implementation{Name: "mesh", Version: version},
		&sdkmcp.ServerOptions{
			Logger:       logger,
			Capabilities: &sdkmcp.ServerCapabilities{Tools: &sdkmcp.ToolCapabilities{}},
		},
	)
	registerTools(server, opts.Controls)
	return server, nil
}

// ServeStdio runs server over stdio, using the SDK's StdioTransport for os.Stdin/os.Stdout
// and IOTransport when custom streams are injected in tests.
func ServeStdio(ctx context.Context, server *sdkmcp.Server, stdin io.ReadCloser, stdout io.Writer) error {
	var transport sdkmcp.Transport
	if stdin == os.Stdin && stdout == os.Stdout {
		transport = &sdkmcp.StdioTransport{}
	} else {
		transport = &sdkmcp.IOTransport{Reader: stdin, Writer: nopWriteCloser{Writer: stdout}}
	}
	if err := server.Run(ctx, transport); err != nil {
		return fmt.Errorf("mcp: serve stdio: %w", err)
	}
	return nil
}

type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }

func boolPtr(v bool) *bool { return &v }

func readOnlyAnnotations() *sdkmcp.ToolAnnotations {
	return &sdkmcp.ToolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: boolPtr(false),
		IdempotentHint:  true,
		OpenWorldHint:   boolPtr(false),
	}
}

func runAnnotations() *sdkmcp.ToolAnnotations {
	return &sdkmcp.ToolAnnotations{
		ReadOnlyHint:    false,
		DestructiveHint: boolPtr(true),
		IdempotentHint:  false,
		OpenWorldHint:   boolPtr(true),
	}
}

func registerTools(server *sdkmcp.Server, controls Controls) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "mesh_hosts",
		Title:       "List Mesh hosts, reachability, and capabilities",
		Description: "List configured Mesh hosts with reachability, freshness, protocol capabilities, and summary notes. Never wakes a host or starts a daemon.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in HostsInput) (*sdkmcp.CallToolResult, agentapi.Envelope, error) {
		req, err := parseHostsRequest(in)
		if err != nil {
			return usageResult("hosts.list", err)
		}
		out, err := controls.ListHosts(ctx, req)
		return finishToolCall("hosts.list", out, err)
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "mesh_sessions",
		Title:       "List terminal sessions on a host",
		Description: "Read a bounded page of human terminal sessions on one Mesh host without attaching or waking the host.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in SessionsInput) (*sdkmcp.CallToolResult, agentapi.Envelope, error) {
		req, err := parseSessionsRequest(in)
		if err != nil {
			return usageResult("sessions.list", err)
		}
		out, err := controls.ListSessions(ctx, req)
		return finishToolCall("sessions.list", out, err)
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "mesh_run",
		Title:       "Run a quick bounded command with no receipt",
		Description: "Run one request-scoped command in an execution context (requires mesh mcp --identity NAME). Pass exactly one of command or argv. Bounds stdout and stderr to output_bytes (default 16384, max 262144), honors cancellation and timeout_ms (default 10000, max 60000), and never retries after dispatch.",
		Annotations: runAnnotations(),
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in RunInput) (*sdkmcp.CallToolResult, agentapi.Envelope, error) {
		req, err := parseRunRequest(in)
		if err != nil {
			return usageResult(RunOperation, err)
		}
		out, err := controls.Run(ctx, req)
		return finishToolCall(RunOperation, out, err)
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "mesh_jobs",
		Title:       "List keyed execution jobs on a host",
		Description: "List cursor-paged keyed execution jobs on one Mesh host or scoped to one context handle without touching any running process.",
		Annotations: readOnlyAnnotations(),
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in JobsInput) (*sdkmcp.CallToolResult, agentapi.Envelope, error) {
		req, err := parseJobsRequest(in)
		if err != nil {
			return usageResult("jobs.list", err)
		}
		out, err := controls.ListJobs(ctx, req)
		return finishToolCall("jobs.list", out, err)
	})
}

func usageResult(operation string, err error) (*sdkmcp.CallToolResult, agentapi.Envelope, error) {
	return buildToolResult(CallOutcome{
		Envelope: agentapi.Envelope{
			Operation: operation,
			Status:    agentapi.StatusError,
			Errors:    []agentapi.Error{agentapi.Usage(operation, err.Error()).Err},
		},
		IsError: true,
	}, operation)
}

func finishToolCall(operation string, outcome CallOutcome, err error) (*sdkmcp.CallToolResult, agentapi.Envelope, error) {
	if err != nil {
		return errorResult(operation, err)
	}
	return buildToolResult(outcome, operation)
}

func errorResult(operation string, err error) (*sdkmcp.CallToolResult, agentapi.Envelope, error) {
	var failure *agentapi.Failure
	if errors.As(err, &failure) {
		item := failure.Err
		if item.Operation == "" {
			item.Operation = operation
		}
		return buildToolResult(CallOutcome{
			Envelope: agentapi.Envelope{
				Operation: operation,
				Status:    agentapi.StatusError,
				Errors:    []agentapi.Error{item},
			},
			IsError: true,
		}, operation)
	}
	return buildToolResult(CallOutcome{
		Envelope: agentapi.Envelope{
			Operation: operation,
			Status:    agentapi.StatusError,
			Errors:    []agentapi.Error{agentapi.Fail(agentapi.InternalError, operation, "", err.Error()).Err},
		},
		IsError: true,
	}, operation)
}

func normalizeEnvelope(envelope agentapi.Envelope, fallbackOp string) agentapi.Envelope {
	if envelope.SchemaVersion == 0 {
		envelope.SchemaVersion = agentapi.SchemaVersion
	}
	if envelope.Operation == "" {
		envelope.Operation = fallbackOp
	}
	if envelope.RequestID == "" {
		envelope.RequestID, _ = agentapi.NewRequestID()
	}
	if envelope.Errors == nil {
		envelope.Errors = []agentapi.Error{}
	}
	for i := range envelope.Errors {
		envelope.Errors[i].Message = agentapi.CleanMessage(envelope.Errors[i].Message)
	}
	return envelope
}

func buildToolResult(outcome CallOutcome, fallbackOp string) (*sdkmcp.CallToolResult, agentapi.Envelope, error) {
	envelope := normalizeEnvelope(outcome.Envelope, fallbackOp)
	isError := outcome.IsError || envelope.Status == agentapi.StatusError
	result := &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{
			&sdkmcp.TextContent{Text: renderOutcomeText(envelope, isError)},
		},
		IsError: isError,
	}
	if outcome.Target != nil && outcome.Target.HostID != "" {
		result.Meta = sdkmcp.Meta{MetaTargetKey: outcome.Target}
	}
	return result, envelope, nil
}
