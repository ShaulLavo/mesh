package mcp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/testenv"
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

func TestServerRejectsDuplicateJSONArgumentKeys(t *testing.T) {
	var runCalls atomic.Int32
	controls := &stubControls{
		runFn: func(_ context.Context, _ RunRequest) (CallOutcome, error) {
			runCalls.Add(1)
			return CallOutcome{}, nil
		},
	}
	server, err := NewServer(ServerOptions{Version: "0.1.0-test", Controls: controls})
	if err != nil {
		t.Fatal(err)
	}
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- ServeStdio(t.Context(), server, serverIn, serverOut)
	}()
	t.Cleanup(func() {
		_ = clientOut.Close()
		_ = clientIn.Close()
		<-done
	})

	scanner := bufio.NewScanner(clientIn)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	roundTrip := func(line string) string {
		t.Helper()
		if _, err := io.WriteString(clientOut, line+"\n"); err != nil {
			t.Fatal(err)
		}
		if !scanner.Scan() {
			t.Fatalf("scanner stopped: %v", scanner.Err())
		}
		return scanner.Text()
	}

	_ = roundTrip(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"dup","version":"1"}}}`)
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`+"\n"); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		line string
	}{
		{
			name: "duplicate_command",
			line: `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_run","arguments":{"context":"` + testContext + `","command":"echo first","command":"echo second"}}}`,
		},
		{
			name: "duplicate_nested_env",
			line: `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mesh_run","arguments":{"context":"` + testContext + `","command":"true","env":{"A":"1","A":"2"}}}}`,
		},
	}
	for _, tc := range cases {
		reply := roundTrip(tc.line)
		if !strings.Contains(reply, `"isError":true`) || !strings.Contains(reply, `"usage.invalid"`) {
			t.Fatalf("%s: expected usage.invalid tool error, got %s", tc.name, reply)
		}
	}
	if got := runCalls.Load(); got != 0 {
		t.Fatalf("controls.Run called %d times on duplicate JSON keys, want 0", got)
	}
}

func TestServeStdioRejectsBatchAfterNegotiating20251125(t *testing.T) {
	server, err := NewServer(ServerOptions{Version: "0.1.0-test", Controls: &stubControls{}})
	if err != nil {
		t.Fatal(err)
	}
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- ServeStdio(t.Context(), server, serverIn, serverOut)
	}()
	t.Cleanup(func() {
		_ = clientOut.Close()
		_ = clientIn.Close()
	})

	scanner := bufio.NewScanner(clientIn)
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"batch","version":"1"}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() || strings.Contains(scanner.Text(), `"error"`) {
		t.Fatalf("initialize failed: text=%q err=%v", scanner.Text(), scanner.Err())
	}
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	// JSON-RPC batching is disallowed after negotiating 2025-11-25, including
	// when the preceding request omitted a trailing newline.
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","id":2,"method":"ping"}`); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() || strings.Contains(scanner.Text(), `"error"`) {
		t.Fatalf("ping without newline failed: text=%q err=%v", scanner.Text(), scanner.Err())
	}
	if _, err := io.WriteString(clientOut, `[{"jsonrpc":"2.0","id":3,"method":"ping"}]`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "batching") {
			t.Fatalf("ServeStdio err = %v, want batching rejection error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio did not reject JSON-RPC batch after negotiating 2025-11-25")
	}
}

func TestServeStdioCancelsInFlightHandlerOnContextCancel(t *testing.T) {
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
	server, err := NewServer(ServerOptions{Version: "0.1.0-test", Controls: controls})
	if err != nil {
		t.Fatal(err)
	}
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	serveCtx, cancelServe := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- ServeStdio(serveCtx, server, serverIn, serverOut)
	}()
	t.Cleanup(func() {
		cancelServe()
		_ = clientOut.Close()
		_ = clientIn.Close()
	})

	scanner := bufio.NewScanner(clientIn)
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"sig","version":"1"}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatalf("init scan failed: %v", scanner.Err())
	}
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_run","arguments":{"context":"`+testContext+`","command":"sleep 30"}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}

	cancelServe()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight handler context was not cancelled when ServeStdio context cancelled")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ServeStdio err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio did not return promptly after context cancel")
	}
}

func TestServeStdioExitsOnEOFWithBackpressuredStdout(t *testing.T) {
	writeStarted := make(chan struct{})
	controls := &stubControls{
		runFn: func(_ context.Context, req RunRequest) (CallOutcome, error) {
			code := 0
			big := strings.Repeat("x", 64<<10)
			return CallOutcome{
				Envelope: agentapi.Envelope{
					Operation: RunOperation,
					Status:    agentapi.StatusOK,
					Data: RunResultData{
						Target:      TargetMeta{HostID: req.Context.HostID, ContextID: req.Context.String()},
						State:       RunStateExited,
						Termination: agentapi.ExecutionTermination{Kind: "exit", Code: &code},
						Stdout:      RunStreamData{Encoding: encodingUTF8, Data: big, TotalBytes: int64(len(big)), CloseReason: "eof"},
						Stderr:      RunStreamData{Encoding: encodingUTF8, CloseReason: "eof"},
					},
				},
			}, nil
		},
	}
	server, err := NewServer(ServerOptions{Version: "0.1.0-test", Controls: controls})
	if err != nil {
		t.Fatal(err)
	}
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	var writes atomic.Int32
	watchedOut := &notifySecondWriteCloser{
		WriteCloser: serverOut,
		writes:      &writes,
		onSecond:    func() { close(writeStarted) },
	}
	done := make(chan error, 1)
	go func() {
		done <- ServeStdio(t.Context(), server, serverIn, watchedOut)
	}()
	t.Cleanup(func() {
		_ = clientOut.Close()
		_ = clientIn.Close()
	})

	scanner := bufio.NewScanner(clientIn)
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"bp","version":"1"}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatalf("init scan failed: %v", scanner.Err())
	}
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_run","arguments":{"context":"`+testContext+`","command":"big"}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not reach blocked stdout write")
	}

	// Leave clientIn open and unread; close stdin.
	if err := clientOut.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeStdio err on EOF with backpressured stdout = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio hung on stdin EOF while stdout write was blocked")
	}
}

type notifySecondWriteCloser struct {
	io.WriteCloser
	writes   *atomic.Int32
	onSecond func()
}

func (n *notifySecondWriteCloser) Write(p []byte) (int, error) {
	if n.writes.Add(1) == 2 && n.onSecond != nil {
		n.onSecond()
	}
	written, err := n.WriteCloser.Write(p)
	if err != nil {
		return written, fmt.Errorf("write test stdout: %w", err)
	}
	return written, nil
}

// brokenAfterFirstWrite accepts the initialize reply, then fails like a closed
// stdout and reports that failure once.
type brokenAfterFirstWrite struct {
	writes atomic.Int32
	failed chan struct{}
}

var errStdoutBroken = errors.New("stdout broken")

func (w *brokenAfterFirstWrite) Write(p []byte) (int, error) {
	if w.writes.Add(1) == 1 {
		return len(p), nil
	}
	if w.writes.Load() == 2 {
		close(w.failed)
	}
	return 0, errStdoutBroken
}

func TestServeStdioKeepsStdoutFailureOverLaterBatch(t *testing.T) {
	started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHandler)
	controls := &stubControls{
		hostsFn: func(ctx context.Context, _ ListHostsRequest) (CallOutcome, error) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			// Holding the handler keeps the session reading until the guard has the batch.
			<-release
			return CallOutcome{}, ctx.Err()
		},
	}
	server, err := NewServer(ServerOptions{Version: "0.1.0-test", Controls: controls})
	if err != nil {
		t.Fatal(err)
	}
	serverIn, clientOut := io.Pipe()
	stdout := &brokenAfterFirstWrite{failed: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		done <- ServeStdio(t.Context(), server, serverIn, stdout)
	}()
	t.Cleanup(func() { _ = clientOut.Close() })

	for _, line := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"broken","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_hosts","arguments":{}}}`,
	} {
		if _, err := io.WriteString(clientOut, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	waitClosed(t, started, "hosts handler did not start")
	if _, err := io.WriteString(clientOut, `{"jsonrpc":"2.0","id":3,"method":"ping"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, stdout.failed, "ping reply was not written")
	waitClosed(t, cancelled, "stdout failure did not cancel the handler")
	// The batch arrives after stdout already failed; the earlier failure stays
	// the cause.
	batchDelivered := make(chan struct{})
	go func() {
		defer close(batchDelivered)
		_, _ = io.WriteString(clientOut, `[{"jsonrpc":"2.0","id":4,"method":"ping"}]`+"\n")
	}()
	waitClosed(t, batchDelivered, "batch input did not finish")
	releaseHandler()
	select {
	case err := <-done:
		if !errors.Is(err, errStdoutBroken) {
			t.Fatalf("ServeStdio err = %v, want the stdout failure", err)
		}
	case <-time.After(testenv.HangTimeout):
		t.Fatal("ServeStdio did not return after stdout failed")
	}
}

func TestSelectStdioErrorPrecedence(t *testing.T) {
	errInvalidFrame := errors.New("invalid JSON frame")
	canceledWrite := fmt.Errorf("write stdio: %w", context.Canceled)

	cases := []struct {
		name     string
		waitErr  error
		cause    error
		cleanEOF bool
		want     error
	}{
		{
			name:    "stdout_failure_beats_later_batch_wait_error",
			waitErr: errBatchDisallowed,
			cause:   errStdoutBroken,
			want:    errStdoutBroken,
		},
		{
			name:    "stdout_failure_beats_canceled_write",
			waitErr: canceledWrite,
			cause:   errStdoutBroken,
			want:    errStdoutBroken,
		},
		{
			name:     "stdout_failure_beats_clean_eof",
			waitErr:  canceledWrite,
			cause:    errStdoutBroken,
			cleanEOF: true,
			want:     errStdoutBroken,
		},
		{
			name:    "batch_cause_replaces_canceled_write",
			waitErr: canceledWrite,
			cause:   errBatchDisallowed,
			want:    errBatchDisallowed,
		},
		{
			name:    "batch_cause_preserves_other_session_error",
			waitErr: errInvalidFrame,
			cause:   errBatchDisallowed,
			want:    errInvalidFrame,
		},
		{
			name:     "clean_eof_suppresses_canceled_write",
			waitErr:  canceledWrite,
			cleanEOF: true,
			want:     nil,
		},
		{
			name:    "canceled_wait_without_batch_or_eof_stands",
			waitErr: context.Canceled,
			want:    context.Canceled,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := selectStdioError(tc.waitErr, tc.cause, tc.cleanEOF)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("selectStdioError() = %v, want nil", got)
				}
				return
			}
			if !errors.Is(got, tc.want) {
				t.Fatalf("selectStdioError() = %v, want %v", got, tc.want)
			}
		})
	}
}

type alwaysFailWriter struct {
	err error
}

func (w alwaysFailWriter) Write(_ []byte) (int, error) {
	return 0, w.err
}

func TestCancelableWriterLosesToRecordedBatchBeforeCancel(t *testing.T) {
	gate := newShutdownGate()
	if !gate.claimCause(errBatchDisallowed) {
		t.Fatal("expected batch rejection to claim shutdown cause")
	}

	var shutdownCalls atomic.Int32
	// Keep writerCtx live to exercise the window between claimCause and onReadStop.
	writer := newCancelableWriter(t.Context(), alwaysFailWriter{err: errStdoutBroken}, gate.claimCause, func() {
		shutdownCalls.Add(1)
	})
	t.Cleanup(func() { _ = writer.Close() })

	_, err := writer.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Write err = %v, want context.Canceled when batch already claimed cause", err)
	}
	if errors.Is(err, errStdoutBroken) {
		t.Fatalf("Write err = %v, must not surface losing stdout error", err)
	}
	if !errors.Is(gate.shutdownCause(), errBatchDisallowed) {
		t.Fatalf("shutdownCause() = %v, want %v", gate.shutdownCause(), errBatchDisallowed)
	}
	if got := shutdownCalls.Load(); got != 0 {
		t.Fatalf("cancelShutdown called %d times for losing write, want 0", got)
	}
}

func TestCancelableWriterClaimsFirstStdoutFailure(t *testing.T) {
	gate := newShutdownGate()
	var shutdownCalls atomic.Int32
	writer := newCancelableWriter(t.Context(), alwaysFailWriter{err: errStdoutBroken}, gate.claimCause, func() {
		shutdownCalls.Add(1)
		gate.close()
	})
	t.Cleanup(func() { _ = writer.Close() })

	_, err := writer.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"))
	if !errors.Is(err, errStdoutBroken) {
		t.Fatalf("Write err = %v, want %v", err, errStdoutBroken)
	}
	if gate.claimCause(errBatchDisallowed) {
		t.Fatal("later batch rejection must not overwrite recorded stdout failure")
	}
	if !errors.Is(gate.shutdownCause(), errStdoutBroken) {
		t.Fatalf("shutdownCause() = %v, want %v", gate.shutdownCause(), errStdoutBroken)
	}
	if got := shutdownCalls.Load(); got != 1 {
		t.Fatalf("cancelShutdown called %d times, want 1", got)
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testenv.HangTimeout):
		t.Fatal(message)
	}
}

func TestResourceLimitPreservesTheReasonAndAdvice(t *testing.T) {
	for _, tc := range []struct{ operation, message string }{
		{"sessions.list", "session command exceeds the detail limit"},
		{RunOperation, "execution.run: run rate limit exceeded; retry shortly"},
		{RunOperation, "execution.run: too many runs in progress; retry when one finishes"},
	} {
		diagnostic := agentapi.Fail(agentapi.ResourceLimit, tc.operation, "7K3D", tc.message).Err
		text := renderOutcomeText(agentapi.Envelope{Operation: tc.operation, Errors: []agentapi.Error{diagnostic}}, tc.operation == RunOperation)
		if !strings.Contains(text, tc.message) || strings.Contains(text, "concurrent runs") {
			t.Errorf("unexpected advice for %s: %s", tc.operation, text)
		}
	}
}
