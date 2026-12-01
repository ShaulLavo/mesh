package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/protocol"
)

const (
	testHostID  = "khI9qfAZ1eqQXe4C2JhMIfS8lwSL_GC5Aef-MsKEYZE"
	testCtxID   = "0123456789abcdef0123456789abcdef"
	testContext = "mc1." + testHostID + "." + testCtxID
)

type stubControls struct {
	hostsFn    func(context.Context, ListHostsRequest) (CallOutcome, error)
	sessionsFn func(context.Context, ListSessionsRequest) (CallOutcome, error)
	runFn      func(context.Context, RunRequest) (CallOutcome, error)
	jobsFn     func(context.Context, ListJobsRequest) (CallOutcome, error)
}

func (s *stubControls) ListHosts(ctx context.Context, req ListHostsRequest) (CallOutcome, error) {
	if s.hostsFn != nil {
		return s.hostsFn(ctx, req)
	}
	return CallOutcome{
		Envelope: agentapi.Envelope{
			Operation: "hosts.list",
			Status:    agentapi.StatusOK,
			Data:      agentapi.HostsData{Hosts: []agentapi.HostSummary{}},
		},
	}, nil
}

func (s *stubControls) ListSessions(ctx context.Context, req ListSessionsRequest) (CallOutcome, error) {
	if s.sessionsFn != nil {
		return s.sessionsFn(ctx, req)
	}
	return CallOutcome{
		Envelope: agentapi.Envelope{
			Operation: "sessions.list",
			Status:    agentapi.StatusOK,
			Data:      agentapi.SessionPage{HostID: testHostID, Freshness: agentapi.FreshnessLive, Sessions: []agentapi.SessionSummary{}},
		},
	}, nil
}

func (s *stubControls) Run(ctx context.Context, req RunRequest) (CallOutcome, error) {
	if s.runFn != nil {
		return s.runFn(ctx, req)
	}
	code := 0
	return CallOutcome{
		Envelope: agentapi.Envelope{
			Operation: RunOperation,
			Status:    agentapi.StatusOK,
			Data: RunResultData{
				Target:      TargetMeta{HostID: req.Context.HostID, ContextID: req.Context.String()},
				State:       RunStateExited,
				Termination: agentapi.ExecutionTermination{Kind: "exit", Code: &code},
				Stdout:      RunStreamData{Encoding: encodingUTF8, Data: "ok\n", TotalBytes: 3, CloseReason: "eof"},
				Stderr:      RunStreamData{Encoding: encodingUTF8, CloseReason: "eof"},
			},
		},
		Target: &TargetMeta{HostID: req.Context.HostID, ContextID: req.Context.String()},
	}, nil
}

func (s *stubControls) ListJobs(ctx context.Context, req ListJobsRequest) (CallOutcome, error) {
	if s.jobsFn != nil {
		return s.jobsFn(ctx, req)
	}
	return CallOutcome{
		Envelope: agentapi.Envelope{
			Operation: "jobs.list",
			Status:    agentapi.StatusOK,
			Data:      JobListData{HostID: testHostID, Freshness: agentapi.FreshnessLive, Jobs: []JobListItem{}},
		},
	}, nil
}

func connectTestServer(t *testing.T, controls Controls, opts *sdkmcp.ClientSessionOptions) *sdkmcp.ClientSession {
	t.Helper()
	server, err := NewServer(ServerOptions{Version: "0.1.0-test", Controls: controls})
	if err != nil {
		t.Fatal(err)
	}
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- ServeStdio(t.Context(), server, serverIn, serverOut)
		_ = serverOut.Close()
	}()
	t.Cleanup(func() {
		_ = clientOut.Close()
		_ = clientIn.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("stdio server did not exit on EOF")
		}
	})
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	session, err := client.Connect(t.Context(), &sdkmcp.IOTransport{Reader: clientIn, Writer: clientOut}, opts)
	if err != nil {
		t.Fatalf("SDK connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func decodeEnvelope(t *testing.T, res *sdkmcp.CallToolResult) agentapi.Envelope {
	t.Helper()
	if res == nil || res.StructuredContent == nil {
		t.Fatalf("missing structuredContent in %+v", res)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var env agentapi.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode envelope %s: %v", raw, err)
	}
	return env
}

func TestServerToolCatalogAndHandshakes(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts *sdkmcp.ClientSessionOptions
	}{
		{name: "default_handshake", opts: nil},
		{name: "protocol_2025_11_25", opts: &sdkmcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"}},
		{name: "protocol_2026_07_28", opts: &sdkmcp.ClientSessionOptions{ProtocolVersion: "2026-07-28"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := connectTestServer(t, &stubControls{}, tc.opts)
			listed, err := session.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatalf("ListTools: %v", err)
			}
			got := make([]string, 0, len(listed.Tools))
			for _, tool := range listed.Tools {
				got = append(got, tool.Name)
			}
			want := []string{"mesh_hosts", "mesh_jobs", "mesh_run", "mesh_sessions"}
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("tools = %v, want %v", got, want)
			}
		})
	}
}

func TestServerValidationAndMalformedCalls(t *testing.T) {
	session := connectTestServer(t, &stubControls{}, nil)

	// Unknown tool returns a protocol error.
	if _, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "mesh_exec", Arguments: map[string]any{}}); err == nil {
		t.Fatal("expected error for retired tool mesh_exec")
	}

	// Extra arguments (including credential injection attempts) are rejected by the schema.
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"extra_identity_on_run", "mesh_run", map[string]any{"context": testContext, "command": "true", "identity": "other"}},
		{"extra_caller_on_jobs", "mesh_jobs", map[string]any{"host": testHostID, "caller": "mac1_fake"}},
		{"wrong_type_timeout", "mesh_hosts", map[string]any{"timeout_ms": "fast"}},
		{"bad_context_handle", "mesh_run", map[string]any{"context": "not-a-handle", "command": "true"}},
		{"both_command_and_argv", "mesh_run", map[string]any{"context": testContext, "command": "true", "argv": []string{"/bin/true"}}},
		{"neither_command_nor_argv", "mesh_run", map[string]any{"context": testContext}},
		{"reserved_env_prefix", "mesh_run", map[string]any{"context": testContext, "command": "true", "env": map[string]string{"MESH_TOKEN": "1"}}},
		{"timeout_below_min", "mesh_run", map[string]any{"context": testContext, "command": "true", "timeout_ms": 10}},
		{"output_bytes_above_max", "mesh_run", map[string]any{"context": testContext, "command": "true", "output_bytes": 1 << 20}},
		{"sessions_missing_host", "mesh_sessions", map[string]any{}},
		{"jobs_missing_scope", "mesh_jobs", map[string]any{}},
		{"jobs_host_context_mismatch", "mesh_jobs", map[string]any{"host": "other", "context": testContext}},
		{"jobs_limit_out_of_range", "mesh_jobs", map[string]any{"host": testHostID, "limit": 501}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			if err != nil {
				return
			}
			if !res.IsError {
				t.Fatalf("%s unexpectedly succeeded: %+v", tc.name, res)
			}
		})
	}
}

func TestServerHonorsCancellation(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	controls := &stubControls{
		runFn: func(ctx context.Context, _ RunRequest) (CallOutcome, error) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return CallOutcome{}, ctx.Err()
		},
	}
	session := connectTestServer(t, controls, nil)

	callCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := session.CallTool(callCtx, &sdkmcp.CallToolParams{
			Name:      "mesh_run",
			Arguments: map[string]any{"context": testContext, "command": "sleep 30"},
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("run handler did not start")
	}
	cancel()

	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("handler context was not cancelled by client cancellation")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CallTool err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CallTool did not return after cancel")
	}
}

func TestServerBinaryAndControlEscapingInRunOutput(t *testing.T) {
	code := 0
	rawBinary := []byte{0xff, 0x00, 0x01, 0x02}
	controls := &stubControls{
		runFn: func(_ context.Context, req RunRequest) (CallOutcome, error) {
			result := BuildRunResult(&protocol.ExecutionRunResult{
				Termination:    protocol.ExecutionTermination{Kind: "exit", Code: &code},
				DurationMillis: 12,
				Stdout:         protocol.ExecutionRunStream{Bytes: []byte("a\x1b[2Jb\x07"), Total: 7, CloseReason: "eof"},
				Stderr:         protocol.ExecutionRunStream{Bytes: rawBinary, Total: 400, Truncated: true, CloseReason: "eof"},
			}, TargetMeta{HostID: req.Context.HostID, ContextID: req.Context.String()})
			return CallOutcome{
				Envelope: agentapi.Envelope{Operation: RunOperation, Status: agentapi.StatusOK, Data: result},
				Target:   &result.Target,
			}, nil
		},
	}
	session := connectTestServer(t, controls, nil)

	res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "mesh_run",
		Arguments: map[string]any{"context": testContext, "argv": []string{"/bin/true"}},
	})
	if err != nil || res.IsError {
		t.Fatalf("mesh_run: res=%+v err=%v", res, err)
	}
	env := decodeEnvelope(t, res)
	if env.Operation != RunOperation || env.Status != agentapi.StatusOK {
		t.Fatalf("envelope = %+v", env)
	}
	text := res.Content[0].(*sdkmcp.TextContent).Text
	if strings.Contains(text, "\x1b") || strings.Contains(text, "\x07") || !strings.Contains(text, `\u001b`) {
		t.Fatalf("control characters leaked into text: %q", text)
	}
	if !strings.Contains(text, base64.StdEncoding.EncodeToString(rawBinary)) {
		t.Fatalf("binary base64 missing from text: %q", text)
	}
}

func TestServerFailureEnvelopePropagation(t *testing.T) {
	controls := &stubControls{
		jobsFn: func(_ context.Context, _ ListJobsRequest) (CallOutcome, error) {
			return CallOutcome{}, agentapi.Fail(agentapi.AccessDenied, "jobs.list", testHostID, "device revoked")
		},
	}
	session := connectTestServer(t, controls, nil)

	res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "mesh_jobs",
		Arguments: map[string]any{"host": testHostID},
	})
	if err != nil {
		t.Fatalf("unexpected protocol error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected tool error, got %+v", res)
	}
	env := decodeEnvelope(t, res)
	if env.Status != agentapi.StatusError || len(env.Errors) != 1 || env.Errors[0].Code != agentapi.AccessDenied {
		t.Fatalf("unexpected error envelope: %+v", env)
	}
}
