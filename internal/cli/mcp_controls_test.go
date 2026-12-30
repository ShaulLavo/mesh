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
	"github.com/shaul/mesh/internal/testenv"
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

func recordMaxActive(active, maxActive *atomic.Int32) {
	cur := active.Add(1)
	for {
		prev := maxActive.Load()
		if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
			return
		}
	}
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
			recordMaxActive(&active, &maxActive)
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
	deadline := time.Now().Add(testenv.HangTimeout)
	for closed.Load() < dials.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if closed.Load() < dials.Load() {
		t.Fatalf("closed = %d, dials = %d; idle connections not retired", closed.Load(), dials.Load())
	}
}

func TestMCPHostPoolConcurrentHostInfoRace(t *testing.T) {
	host := HostRecord{
		ID:           inlineTestHost,
		MeshIdentity: inlineTestHost,
		MachineName:  "workstation",
		NameRevision: 1,
		Endpoint:     "ws://127.0.0.1:1/control/ws",
	}

	var revision atomic.Uint64
	dial := func(_ context.Context, h HostRecord) (transport.Conn, error) {
		return newPoolFixtureConn(func(req protocol.Control) (protocol.Control, error) {
			if req.Type != protocol.TypeHostInfo {
				return protocol.Control{Type: protocol.TypeError, ErrorCode: protocol.ErrorCodeUnknownControl, Message: "unexpected"}, nil
			}
			rev := revision.Add(1)
			return protocol.Control{
				Type: protocol.TypeHostInfoResult,
				Host: &protocol.HostInfo{
					ID:           h.ID,
					MeshIdentity: h.MeshIdentity,
					MachineName:  "workstation",
					NameRevision: rev,
				},
			}, nil
		}), nil
	}

	pool := newMCPHostPool(dial, time.Now)
	defer pool.Close()

	// Seed one idle connection so concurrent callers immediately reuse and refresh it.
	if _, err := pool.HostInfo(t.Context(), host); err != nil {
		t.Fatalf("seed HostInfo: %v", err)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 25 {
				info, err := pool.HostInfo(t.Context(), host)
				if err != nil {
					t.Errorf("HostInfo: %v", err)
					return
				}
				if info.ID != host.ID || info.MachineName != "workstation" {
					t.Errorf("unexpected HostInfo: %+v", info)
					return
				}
			}
		})
	}
	wg.Wait()
}

type lostReplyConn struct {
	mu          sync.Mutex
	host        HostRecord
	runWrites   *atomic.Int32
	pendingResp *protocol.Control
	failNext    bool
}

func (c *lostReplyConn) WriteFrame(frame protocol.Frame) error {
	req, err := protocol.DecodeControl(frame.Payload)
	if err != nil {
		return fmt.Errorf("decode request: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if req.Type == protocol.TypeHostInfo {
		c.pendingResp = &protocol.Control{
			Type:      protocol.TypeHostInfoResult,
			RequestID: req.RequestID,
			Host: &protocol.HostInfo{
				ID:                        c.host.ID,
				MeshIdentity:              c.host.MeshIdentity,
				MachineName:               "remote",
				NameRevision:              1,
				ExecutionContextSupported: true,
			},
		}
		return nil
	}
	c.runWrites.Add(1)
	c.pendingResp = nil
	c.failNext = true
	return nil
}

func (c *lostReplyConn) ReadFrame() (protocol.Frame, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failNext {
		return protocol.Frame{}, io.EOF
	}
	if c.pendingResp == nil {
		return protocol.Frame{}, io.EOF
	}
	payload, err := c.pendingResp.Encode()
	c.pendingResp = nil
	if err != nil {
		return protocol.Frame{}, fmt.Errorf("encode response: %w", err)
	}
	return protocol.Frame{Kind: protocol.KindControl, Payload: payload}, nil
}

func (c *lostReplyConn) Close() error { return nil }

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

	for _, tc := range []struct {
		name string
		dial func(*atomic.Int32) HostDialer
	}{
		{
			name: "write_error",
			dial: func(attempts *atomic.Int32) HostDialer {
				return func(_ context.Context, h HostRecord) (transport.Conn, error) {
					return newPoolFixtureConn(func(req protocol.Control) (protocol.Control, error) {
						if req.Type == protocol.TypeHostInfo {
							return protocol.Control{
								Type: protocol.TypeHostInfoResult,
								Host: &protocol.HostInfo{ID: h.ID, MeshIdentity: h.MeshIdentity, MachineName: "remote", NameRevision: 1, ExecutionContextSupported: true},
							}, nil
						}
						attempts.Add(1)
						return protocol.Control{}, errors.New("lost reply after dispatch")
					}), nil
				}
			},
		},
		{
			name: "read_eof_after_write",
			dial: func(attempts *atomic.Int32) HostDialer {
				return func(_ context.Context, h HostRecord) (transport.Conn, error) {
					return &lostReplyConn{host: h, runWrites: attempts}, nil
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var runAttempts atomic.Int32
			dial := tc.dial(&runAttempts)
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
		})
	}
}

func TestMCPResolveExactHostIDValidationAndPrecedence(t *testing.T) {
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

	localID, _, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	peerID, _, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sharedID, _, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	hostsPath := filepath.Join(cfg, "hosts.json")
	writeHosts := func(records []HostRecord) {
		t.Helper()
		raw, err := json.Marshal(struct {
			Version int          `json:"version"`
			Hosts   []HostRecord `json:"hosts"`
		}{Version: 1, Hosts: records})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hostsPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeHosts([]HostRecord{
		{ID: inlineTestHost, MeshIdentity: inlineTestHost, Endpoint: "ws://127.0.0.1:1/mesh"},
		// Stale hosts.json entry sharing the local ID must lose to local precedence.
		{ID: localID.ID, MeshIdentity: localID.ID, Endpoint: "ws://127.0.0.1:9/stale"},
	})

	sharePath := filepath.Join(cfg, "connection-sharing.json")
	shareDoc, err := json.Marshal(map[string]any{
		"version": 1,
		"peers": []map[string]any{
			{
				"identity":   peerID.ID,
				"endpoint":   "ws://127.0.0.1:3/mesh",
				"generation": "0123456789abcdef0123456789abcdef",
				"hosts": []map[string]any{
					{"id": sharedID.ID, "meshIdentity": sharedID.ID, "endpoint": "ws://127.0.0.1:2/mesh"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sharePath, shareDoc, 0o600); err != nil {
		t.Fatal(err)
	}

	controls := newMCPControls(&application{dependencies: Dependencies{Now: time.Now}}, nil, "")

	// Configured host resolves (and warms the stat-validated host book).
	gotConfigured, err := controls.resolveExactHostID(inlineTestHost)
	if err != nil || gotConfigured.ID != inlineTestHost || gotConfigured.local {
		t.Fatalf("configured match = (%+v, %v)", gotConfigured, err)
	}
	// Shared connection resolves.
	gotShared, err := controls.resolveExactHostID(sharedID.ID)
	if err != nil || gotShared.ID != sharedID.ID || gotShared.Endpoint != "ws://127.0.0.1:2/mesh" {
		t.Fatalf("shared match = (%+v, %v)", gotShared, err)
	}
	// Local host takes precedence over the stale hosts.json entry.
	gotLocal, err := controls.resolveExactHostID(localID.ID)
	if err != nil || !gotLocal.local || gotLocal.ID != localID.ID {
		t.Fatalf("local precedence = (%+v, %v)", gotLocal, err)
	}

	// Malformed connection-sharing.json must invalidate the warm cache and fail.
	if err := os.WriteFile(sharePath, []byte("{malformed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := controls.resolveExactHostID(inlineTestHost); err == nil {
		t.Fatal("expected error for malformed connection-sharing.json")
	}
	if err := os.WriteFile(sharePath, shareDoc, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := controls.resolveExactHostID(inlineTestHost); err != nil {
		t.Fatalf("recovery after fixing connection-sharing.json: %v", err)
	}

	// Malformed local machine-name.json must invalidate the warm cache and fail.
	namePath := filepath.Join(state, "machine-name.json")
	if err := os.WriteFile(namePath, []byte("{bad-name"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := controls.resolveExactHostID(inlineTestHost); err == nil {
		t.Fatal("expected error for malformed local machine-name.json")
	}
	if err := os.Remove(namePath); err != nil {
		t.Fatal(err)
	}
	if _, err := controls.resolveExactHostID(inlineTestHost); err != nil {
		t.Fatalf("recovery after removing malformed machine-name.json: %v", err)
	}

	// Malformed hosts.json must fail even when resolving the local host ID.
	if err := os.WriteFile(hostsPath, []byte("{bad-hosts"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := controls.resolveExactHostID(localID.ID); err == nil {
		t.Fatal("expected error for malformed hosts.json even on local host ID")
	}

	// Restore valid hosts.json, warm the cache, then verify config dir permission change invalidates it.
	writeHosts([]HostRecord{
		{ID: inlineTestHost, MeshIdentity: inlineTestHost, Endpoint: "ws://127.0.0.1:1/mesh"},
	})
	if _, err := controls.resolveExactHostID(inlineTestHost); err != nil {
		t.Fatalf("warm after restore: %v", err)
	}
	if err := os.Chmod(cfg, 0o770); err != nil { //nolint:gosec // intentional overly permissive mode to test invalidation
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg, 0o700) }) //nolint:gosec // restoring private test config dir mode
	if _, err := controls.resolveExactHostID(inlineTestHost); err == nil {
		t.Fatal("expected error when config directory mode becomes 0770 after warm hit")
	}
	if err := os.Chmod(cfg, 0o700); err != nil { //nolint:gosec // restoring private test config dir mode
		t.Fatal(err)
	}

	// Symlinked hosts.json must never bypass target edits on warm lookups.
	targetPath := filepath.Join(root, "hosts-target.json")
	validHostsRaw, err := os.ReadFile(hostsPath) //nolint:gosec // test temp file
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetPath, validHostsRaw, 0o600); err != nil { //nolint:gosec // test temp file
		t.Fatal(err)
	}
	if err := os.Remove(hostsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, hostsPath); err != nil {
		t.Fatal(err)
	}
	if _, err := controls.resolveExactHostID(inlineTestHost); err != nil {
		t.Fatalf("symlinked hosts.json valid lookup: %v", err)
	}
	if err := os.WriteFile(targetPath, []byte("{broken-symlink-target"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := controls.resolveExactHostID(inlineTestHost); err == nil {
		t.Fatal("expected error after editing symlinked hosts.json target to malformed JSON")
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
			machineName = "workstation"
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

	cases := []warmStdioBenchCase{
		{name: "hosts_live", tool: "mesh_hosts", args: map[string]any{}, wantExchanges: 2},
		{name: "sessions_remote", tool: "mesh_sessions", args: map[string]any{"host": remoteHost.ID}, wantExchanges: 1},
		{name: "jobs_remote", tool: "mesh_jobs", args: map[string]any{"context": ctxHandle}, wantExchanges: 1},
		{name: "run_remote", tool: "mesh_run", args: map[string]any{"context": ctxHandle, "argv": []string{"/bin/true"}}, wantExchanges: 1},
	}

	nextID := 2
	for _, tc := range cases {
		runWarmStdioBenchCase(b, tc, &nextID, roundTrip, &dials, &exchanges)
	}
}

type warmStdioBenchCase struct {
	name          string
	tool          string
	args          map[string]any
	wantExchanges int64
}

func assertHealthyWarmReply(b *testing.B, name string, reply []byte) {
	b.Helper()
	text := string(reply)
	if strings.Contains(text, `"isError":true`) || strings.Contains(text, `"error"`) || !strings.Contains(text, `"status":"ok"`) {
		b.Fatalf("%s unhealthy reply: %s", name, reply)
	}
}

func makeWarmToolCallLine(b *testing.B, nextID *int, tool string, args map[string]any) []byte {
	b.Helper()
	id := *nextID
	*nextID++
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	})
	if err != nil {
		b.Fatal(err)
	}
	return append(raw, '\n')
}

func runWarmStdioBenchCase(b *testing.B, tc warmStdioBenchCase, nextID *int, roundTrip func([]byte) []byte, dials, exchanges *atomic.Int64) {
	b.Helper()
	assertHealthyWarmReply(b, "warmup "+tc.name, roundTrip(makeWarmToolCallLine(b, nextID, tc.tool, tc.args)))
	b.Run(tc.name, func(b *testing.B) {
		startDials := dials.Load()
		startEx := exchanges.Load()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			assertHealthyWarmReply(b, tc.name, roundTrip(makeWarmToolCallLine(b, nextID, tc.tool, tc.args)))
		}
		b.StopTimer()
		gotDials := dials.Load() - startDials
		gotEx := exchanges.Load() - startEx
		if gotDials != 0 {
			b.Fatalf("%s dialed %d times on warm pool, want 0", tc.name, gotDials)
		}
		if gotEx != tc.wantExchanges*int64(b.N) {
			b.Fatalf("%s exchanges = %d, want %d", tc.name, gotEx, tc.wantExchanges*int64(b.N))
		}
		b.ReportMetric(float64(gotDials)/float64(b.N), "dials/op")
		b.ReportMetric(float64(gotEx)/float64(b.N), "exchanges/op")
	})
}
