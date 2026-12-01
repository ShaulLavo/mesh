// Package mcp serves Mesh's typed stdio MCP server on top of the Go MCP SDK.
package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session"
)

const (
	// MetaTargetKey names the target metadata block on tool results.
	MetaTargetKey = "com.github.shaullavo.mesh/target"
	// RunOperation is mesh_run's operation: a request-scoped command with no receipt.
	RunOperation = "commands.run"

	// Run states reported in RunResultData.
	RunStateExited     = "exited"
	RunStateTimedOut   = "timed_out"
	RunStateNotStarted = "not_started"

	// JobStateRunning is the canonical job state string for a live job.
	JobStateRunning = "running"

	jobHandlePrefix        = "mj1"
	canonicalHostIDLen     = 43
	maxContextHandleLength = 80
	encodingUTF8           = "utf-8"
)

// ErrInvalidHandle marks a syntactically malformed opaque Mesh handle.
var ErrInvalidHandle = errors.New("malformed Mesh handle")

// TargetMeta identifies the verified host and optional context a tool touched.
type TargetMeta struct {
	HostID    string `json:"hostId"`
	HostName  string `json:"hostName,omitempty"`
	Account   string `json:"account,omitempty"`
	ContextID string `json:"contextId,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
}

// CallOutcome pairs an agentapi envelope with optional target metadata.
type CallOutcome struct {
	Envelope agentapi.Envelope
	Target   *TargetMeta
	IsError  bool
}

// Controls connects the MCP tool handlers to Mesh's authenticated host controls.
type Controls interface {
	ListHosts(ctx context.Context, req ListHostsRequest) (CallOutcome, error)
	ListSessions(ctx context.Context, req ListSessionsRequest) (CallOutcome, error)
	Run(ctx context.Context, req RunRequest) (CallOutcome, error)
	ListJobs(ctx context.Context, req ListJobsRequest) (CallOutcome, error)
}

// ContextRef identifies one durable execution context on a host.
type ContextRef struct {
	HostID    string
	ContextID string
}

// String renders the canonical opaque context handle.
func (r ContextRef) String() string {
	return protocol.ContextHandle(r.HostID, r.ContextID)
}

// ParseContextHandle validates and decodes a mc1.<hostId>.<contextId> handle.
func ParseContextHandle(raw string) (ContextRef, error) {
	if len(raw) == 0 || len(raw) > maxContextHandleLength {
		return ContextRef{}, fmt.Errorf("%w: expected mc1.<hostId>.<contextId>", ErrInvalidHandle)
	}
	hostID, contextID, err := protocol.ParseContextHandle(raw)
	if err != nil {
		return ContextRef{}, fmt.Errorf("%w: expected mc1.<hostId>.<contextId>", ErrInvalidHandle)
	}
	if err := ValidateHostID(hostID); err != nil {
		return ContextRef{}, fmt.Errorf("%w: %w", ErrInvalidHandle, err)
	}
	if err := ValidateHexID(contextID); err != nil {
		return ContextRef{}, fmt.Errorf("%w: %w", ErrInvalidHandle, err)
	}
	return ContextRef{HostID: hostID, ContextID: contextID}, nil
}

// FormatJobHandle builds and validates a canonical mj1.<hostId>.<sessionId>.<instance> handle.
func FormatJobHandle(hostID, sessionID, instance string) (string, error) {
	if err := ValidateHostID(hostID); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidHandle, err)
	}
	parsed, err := session.ParseID(sessionID)
	if err != nil || parsed != sessionID {
		return "", fmt.Errorf("%w: invalid session ID", ErrInvalidHandle)
	}
	if err := ValidateHexID(instance); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidHandle, err)
	}
	return jobHandlePrefix + "." + hostID + "." + sessionID + "." + instance, nil
}

// ValidateHostID checks that id is a canonical 32-byte Ed25519 host ID in unpadded base64url.
func ValidateHostID(id string) error {
	if len(id) != canonicalHostIDLen {
		return errors.New("expected a canonical 43-character Mesh host ID")
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(id)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != id {
		return errors.New("expected a canonical base64url Mesh host ID")
	}
	return nil
}

// ValidateHexID checks that value is a canonical 32-character lowercase hex ID.
func ValidateHexID(value string) error {
	if len(value) != 32 {
		return errors.New("expected a 32-character lowercase hex ID")
	}
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != value {
		return errors.New("expected a canonical 32-character lowercase hex ID")
	}
	return nil
}

// ListHostsRequest configures mesh_hosts.
type ListHostsRequest struct {
	Cached  bool
	Timeout time.Duration
}

// ListSessionsRequest configures mesh_sessions.
type ListSessionsRequest struct {
	Host    string
	All     bool
	Detail  bool
	Limit   int
	Page    string
	Timeout time.Duration
}

// RunRequest configures one request-scoped mesh_run invocation.
type RunRequest struct {
	Context     ContextRef
	Command     string
	Argv        []string
	Cwd         string
	Env         map[string]string
	TimeoutMS   int
	OutputBytes int
}

// ListJobsRequest configures cursor-paged mesh_jobs.
type ListJobsRequest struct {
	Host    string
	Context *ContextRef
	All     bool
	Limit   int
	Page    string
	Timeout time.Duration
}

// RunStreamData is one bounded stream of a mesh_run result.
type RunStreamData struct {
	Encoding    string `json:"encoding"`
	Data        string `json:"data"`
	TotalBytes  int64  `json:"totalBytes"`
	Truncated   bool   `json:"truncated"`
	CloseReason string `json:"closeReason"`
}

// RunResultData is the structured result of mesh_run.
type RunResultData struct {
	Target      TargetMeta                    `json:"target"`
	State       string                        `json:"state"`
	Termination agentapi.ExecutionTermination `json:"termination"`
	DurationMS  int64                         `json:"durationMs"`
	Stdout      RunStreamData                 `json:"stdout"`
	Stderr      RunStreamData                 `json:"stderr"`
}

// JobListItem summarizes one execution job returned by mesh_jobs.
type JobListItem struct {
	Job       string     `json:"job"`
	HostID    string     `json:"hostId"`
	SessionID string     `json:"sessionId"`
	Instance  string     `json:"instance"`
	ContextID string     `json:"contextId,omitempty"`
	State     string     `json:"state"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
	ExitCode  *int       `json:"exitCode,omitempty"`
	Cwd       string     `json:"cwd,omitempty"`
}

// JobListData is one cursor-bounded page of execution jobs.
type JobListData struct {
	HostID    string             `json:"hostId"`
	Freshness agentapi.Freshness `json:"freshness"`
	Jobs      []JobListItem      `json:"jobs"`
	NextPage  *string            `json:"nextPage"`
}

// RunControl builds the execution.run control for req without caller or request ID.
func RunControl(req RunRequest) protocol.Control {
	return protocol.Control{
		Type:          protocol.TypeExecutionRun,
		Command:       req.Argv,
		Cwd:           req.Cwd,
		TimeoutMillis: req.TimeoutMS,
		OutputBytes:   req.OutputBytes,
		ExecutionContext: &protocol.ExecutionContextRequest{
			ContextID:    req.Context.ContextID,
			ShellCommand: req.Command,
			Env:          req.Env,
		},
	}
}

// BuildRunResult converts the daemon's execution.run reply into RunResultData.
func BuildRunResult(result *protocol.ExecutionRunResult, target TargetMeta) RunResultData {
	t := result.Termination
	data := RunResultData{
		Target:      target,
		State:       RunStateExited,
		Termination: agentapi.ExecutionTermination{Kind: t.Kind, Code: t.Code, Signal: t.Signal, Reason: t.Reason},
		DurationMS:  result.DurationMillis,
		Stdout:      buildRunStream(result.Stdout),
		Stderr:      buildRunStream(result.Stderr),
	}
	if t.Kind == RunStateNotStarted {
		data.State = RunStateNotStarted
		return data
	}
	if result.TimedOut {
		data.State = RunStateTimedOut
	}
	return data
}

func buildRunStream(s protocol.ExecutionRunStream) RunStreamData {
	encoding, encoded := EncodeOutputBytes(s.Bytes)
	return RunStreamData{
		Encoding:    encoding,
		Data:        encoded,
		TotalBytes:  s.Total,
		Truncated:   s.Truncated,
		CloseReason: s.CloseReason,
	}
}

// EncodeOutputBytes returns utf-8 for valid NUL-free UTF-8, otherwise base64.
func EncodeOutputBytes(data []byte) (encoding, encoded string) {
	if utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
		return encodingUTF8, string(data)
	}
	return "base64", base64.StdEncoding.EncodeToString(data)
}

// JobStateFromReceipt maps an execution receipt's phase and termination to a concise job state.
func JobStateFromReceipt(receipt *agentapi.ExecutionReceipt) string {
	if receipt == nil {
		return "unknown"
	}
	if receipt.Phase == "live" {
		return JobStateRunning
	}
	if receipt.Phase == "terminal" && receipt.Result != nil && receipt.Result.Termination.Kind != "" {
		if receipt.Result.Termination.Kind == "exit" {
			return RunStateExited
		}
		return receipt.Result.Termination.Kind
	}
	return receipt.Phase
}

func requireNonEmpty(value, name string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return trimmed, nil
}
