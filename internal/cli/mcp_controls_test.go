package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/hostprofile"
	"github.com/shaul/mesh/internal/identity"
	meshmcp "github.com/shaul/mesh/internal/mcp"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/transport"
)

type closeCountingConn struct {
	transport.Conn
	closed *atomic.Int32
}

func (c *closeCountingConn) Close() error {
	c.closed.Add(1)
	if err := c.Conn.Close(); err != nil {
		return fmt.Errorf("close fixture conn: %w", err)
	}
	return nil
}

func TestMCPHostPoolReuseConcurrencyAndIdleExpiry(t *testing.T) {
	host := HostRecord{
		ID:           inlineTestHost,
		MeshIdentity: inlineTestHost,
		MachineName:  "pc",
		NameRevision: 1,
		Endpoint:     "ws://127.0.0.1:1/control/ws",
	}

	var dials atomic.Int32
	var active atomic.Int32
	var maxActive atomic.Int32
	var closed atomic.Int32
	var zeroRev uint64
	ctxReplyBytes, _ := json.Marshal(hostprofile.ContextReply{
		Host:  hostprofile.WireSection{State: hostprofile.StateAbsent, Completeness: hostprofile.Full, Revision: &zeroRev},
		Fleet: hostprofile.WireSection{State: hostprofile.StateAbsent, Completeness: hostprofile.Full, Revision: &zeroRev},
	})

	dial := func(_ context.Context, h HostRecord) (transport.Conn, error) {
		dials.Add(1)
		fc := newPoolFixtureConn(func(req protocol.Control) (protocol.Control, error) {
			if req.Type == protocol.TypeHostInfo {
				return protocol.Control{
					Type: protocol.TypeHostInfoResult,
					Host: &protocol.HostInfo{ID: h.ID, MeshIdentity: h.MeshIdentity, MachineName: "pc", NameRevision: 1, ExecutionPipeSupported: true},
				}, nil
			}
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			active.Add(-1)
			return protocol.Control{Type: protocol.TypeHostContextResult, Context: ctxReplyBytes}, nil
		})
		return &closeCountingConn{Conn: fc, closed: &closed}, nil
	}

	pool := newMCPHostPoolWithIdle(dial, time.Now, 80*time.Millisecond)
	defer pool.Close()

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, _, err := pool.HostContext(t.Context(), host, true); err != nil {
				t.Errorf("HostContext: %v", err)
			}
		})
	}
	wg.Wait()
	if got := maxActive.Load(); got > mcpPoolShortLimit {
		t.Fatalf("max concurrent short controls = %d, want <= %d", got, mcpPoolShortLimit)
	}
	if dials.Load() > mcpPoolShortLimit {
		t.Fatalf("dials = %d, want <= %d", dials.Load(), mcpPoolShortLimit)
	}

	// Wait for idle sweeper to close pooled connections.
	deadline := time.Now().Add(2 * time.Second)
	for closed.Load() < dials.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if closed.Load() < dials.Load() {
		t.Fatalf("closed = %d, dials = %d; idle connections not retired", closed.Load(), dials.Load())
	}
}

func TestMCPRunUnknownOutcomeWithoutRetry(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "config")
	state := filepath.Join(root, "state")
	for _, dir := range []string{cfg, state} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MESH_CONFIG_DIR", cfg)
	t.Setenv("MESH_STATE_DIR", state)

	if _, _, err := identity.LoadOrCreate(state); err != nil {
		t.Fatal(err)
	}
	remoteHost := HostRecord{
		ID:           inlineTestHost,
		MeshIdentity: inlineTestHost,
		Endpoint:     "ws://127.0.0.1:1/control/ws",
	}
	raw, _ := json.Marshal(struct {
		Version int          `json:"version"`
		Hosts   []HostRecord `json:"hosts"`
	}{Version: 1, Hosts: []HostRecord{remoteHost}})
	if err := os.WriteFile(filepath.Join(cfg, "hosts.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	var runAttempts atomic.Int32
	dial := func(_ context.Context, h HostRecord) (transport.Conn, error) {
		return newPoolFixtureConn(func(req protocol.Control) (protocol.Control, error) {
			if req.Type == protocol.TypeHostInfo {
				return protocol.Control{
					Type: protocol.TypeHostInfoResult,
					Host: &protocol.HostInfo{ID: h.ID, MeshIdentity: h.MeshIdentity, MachineName: "remote", NameRevision: 1, ExecutionContextSupported: true},
				}, nil
			}
			runAttempts.Add(1)
			return protocol.Control{}, errors.New("lost reply after dispatch")
		}), nil
	}

	app := &application{dependencies: Dependencies{DialPassive: dial, Now: time.Now}}
	pool := newMCPHostPool(dial, time.Now)
	defer pool.Close()
	controls := newMCPControls(app, pool, protocol.CallerCredential("mac1_0000000000000000000000000000000000000000000000000000000000000000"))

	out, err := controls.Run(t.Context(), meshmcp.RunRequest{
		Context:     meshmcp.ContextRef{HostID: inlineTestHost, ContextID: "0123456789abcdef0123456789abcdef"},
		Argv:        []string{"/bin/true"},
		TimeoutMS:   5000,
		OutputBytes: 1024,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.IsError || len(out.Envelope.Errors) != 1 || out.Envelope.Errors[0].Code != agentapi.RequestOutcomeUnknown {
		t.Fatalf("expected request.outcome_unknown, got %+v", out)
	}
	if runAttempts.Load() != 1 {
		t.Fatalf("run attempts = %d, want 1 (must never retry)", runAttempts.Load())
	}
}

func BenchmarkN9WarmStdio(b *testing.B) {
	b.Setenv("MCPGODEBUG", "")
	root := b.TempDir()
	cfg := filepath.Join(root, "config")
	state := filepath.Join(root, "state")
	for _, dir := range []string{cfg, state} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			b.Fatal(err)
		}
	}
	b.Setenv("MESH_CONFIG_DIR", cfg)
	b.Setenv("MESH_STATE_DIR", state)

	localID, _, err := identity.LoadOrCreate(state)
	if err != nil {
		b.Fatal(err)
	}
	remoteHost := HostRecord{
		ID:           inlineTestHost,
		MeshIdentity: inlineTestHost,
		Endpoint:     "ws://127.0.0.1:1/control/ws",
	}
	hostsJSON, err := json.Marshal(struct {
		Version int          `json:"version"`
		Hosts   []HostRecord `json:"hosts"`
	}{Version: 1, Hosts: []HostRecord{remoteHost}})
	if err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "hosts.json"), hostsJSON, 0o600); err != nil {
		b.Fatal(err)
	}

	var dials atomic.Int64
	var exchanges atomic.Int64
	codeZero := 0
	var zeroRev uint64
	replyCtxBytes, _ := json.Marshal(hostprofile.ContextReply{
		Host:  hostprofile.WireSection{State: hostprofile.StateAbsent, Completeness: hostprofile.Summary, Revision: &zeroRev},
		Fleet: hostprofile.WireSection{State: hostprofile.StateAbsent, Completeness: hostprofile.Summary, Revision: &zeroRev},
	})
	dial := func(_ context.Context, host HostRecord) (transport.Conn, error) {
		dials.Add(1)
		targetID := host.ID
		machineName := "remote"
		if host.local {
			targetID = localID.ID
			machineName = "local"
		}
		return newPoolFixtureConn(func(req protocol.Control) (protocol.Control, error) {
			exchanges.Add(1)
			switch req.Type {
			case protocol.TypeHostInfo:
				return protocol.Control{
					Type: protocol.TypeHostInfoResult,
					Host: &protocol.HostInfo{ID: targetID, MeshIdentity: targetID, MachineName: machineName, NameRevision: 1, ExecutionPipeSupported: true, ExecutionContextSupported: true},
				}, nil
			case protocol.TypeHostContext:
				return protocol.Control{Type: protocol.TypeHostContextResult, Context: replyCtxBytes}, nil
			case protocol.TypeList:
				return protocol.Control{Type: protocol.TypeListed, Sessions: []protocol.SessionInfo{}}, nil
			case protocol.TypeExecutionList:
				return protocol.Control{Type: protocol.TypeExecutionListed, ExecutionReceipts: []protocol.ExecutionReceipt{}}, nil
			case protocol.TypeExecutionRun:
				return protocol.Control{
					Type: protocol.TypeExecutionRunResult,
					ExecutionRun: &protocol.ExecutionRunResult{
						Termination:     protocol.ExecutionTermination{Kind: "exit", Code: &codeZero},
						Cwd:             "/work",
						ContextRevision: 1,
						StartedAt:       time.Now().UTC(),
						DurationMillis:  1,
						Stdout:          protocol.ExecutionRunStream{Bytes: []byte("hello\n"), Total: 6, CloseReason: "eof"},
						Stderr:          protocol.ExecutionRunStream{CloseReason: "eof"},
					},
				}, nil
			default:
				return protocol.Control{Type: protocol.TypeError, ErrorCode: protocol.ErrorCodeUnknownControl, Message: "unexpected"}, nil
			}
		}), nil
	}

	app := &application{dependencies: Dependencies{DialPassive: dial, Now: time.Now}}
	pool := newMCPHostPool(dial, time.Now)
	defer pool.Close()
	controls := newMCPControls(app, pool, protocol.CallerCredential("mac1_0000000000000000000000000000000000000000000000000000000000000000"))

	srv, err := meshmcp.NewServer(meshmcp.ServerOptions{Version: "0.0.0-bench", Controls: controls})
	if err != nil {
		b.Fatal(err)
	}
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- meshmcp.ServeStdio(b.Context(), srv, serverIn, serverOut)
		_ = serverOut.Close()
	}()
	b.Cleanup(func() {
		_ = clientOut.Close()
		_ = clientIn.Close()
		<-done
	})

	scanner := bufio.NewScanner(clientIn)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	roundTrip := func(line []byte) []byte {
		if _, err := clientOut.Write(line); err != nil {
			b.Fatal(err)
		}
		if !scanner.Scan() {
			b.Fatalf("scanner stopped: %v", scanner.Err())
		}
		return scanner.Bytes()
	}
	initReply := roundTrip([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"bench","version":"1.0"}}}` + "\n"))
	if strings.Contains(string(initReply), `"error"`) {
		b.Fatalf("initialize failed: %s", initReply)
	}
	if _, err := clientOut.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}` + "\n")); err != nil {
		b.Fatal(err)
	}

	ctxHandle := protocol.ContextHandle(remoteHost.ID, "0123456789abcdef0123456789abcdef")

	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"hosts_live", "mesh_hosts", map[string]any{}},
		{"sessions_remote", "mesh_sessions", map[string]any{"host": remoteHost.ID}},
		{"jobs_remote", "mesh_jobs", map[string]any{"context": ctxHandle}},
		{"run_remote", "mesh_run", map[string]any{"context": ctxHandle, "argv": []string{"/bin/true"}}},
	}

	nextID := 2
	for _, tc := range cases {
		makeLine := func() []byte {
			id := nextID
			nextID++
			req := map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"method":  "tools/call",
				"params":  map[string]any{"name": tc.tool, "arguments": tc.args},
			}
			raw, err := json.Marshal(req)
			if err != nil {
				b.Fatal(err)
			}
			return append(raw, '\n')
		}
		warmReply := roundTrip(makeLine())
		if strings.Contains(string(warmReply), `"isError":true`) || strings.Contains(string(warmReply), `"error"`) {
			b.Fatalf("warmup %s: %s", tc.name, warmReply)
		}
		b.Run(tc.name, func(b *testing.B) {
			startDials := dials.Load()
			startEx := exchanges.Load()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				reply := roundTrip(makeLine())
				if strings.Contains(string(reply), `"isError":true`) || strings.Contains(string(reply), `"error"`) {
					b.Fatalf("%s: %s", tc.name, reply)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(dials.Load()-startDials)/float64(b.N), "dials/op")
			b.ReportMetric(float64(exchanges.Load()-startEx)/float64(b.N), "exchanges/op")
		})
	}
}
