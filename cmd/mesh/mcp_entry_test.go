package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/identity"
	meshmcp "github.com/shaul/mesh/internal/mcp"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/testenv"
	"github.com/shaul/mesh/internal/transport"
)

func TestMCPEntryStdoutCleanliness(t *testing.T) {
	if encoded := os.Getenv("MESH_TEST_MCP_ARGS"); encoded != "" {
		var args []string
		if err := json.Unmarshal([]byte(encoded), &args); err != nil {
			panic(err)
		}
		os.Args = append([]string{"mesh"}, args...)
		main()
		os.Exit(0)
	}

	root := t.TempDir()
	config := filepath.Join(root, "config")
	state := filepath.Join(root, "state")

	// Usage, retired modes, and startup errors exit 2 with empty stdout and diagnostic on stderr.
	for _, args := range [][]string{
		{"mcp", "--bogus"},
		{"mcp", "unexpected-arg"},
		{"mcp", "--privacy"},
		{"--privacy", "mcp"},
		{"mcp", "--http", "127.0.0.1:0"},
		{"mcp", "--allow-origin", "http://127.0.0.1:3000"},
		{"mcp", "--token-file", "/tmp/tok"},
		{"mcp", "--profile", "dev"},
		{"mcp", "connect", "local/svc"},
		{"mcp", "token", "rotate"},
		{"mcp", "profile", "show"},
		{"mcp", "publish", "svc"},
		{"mcp", "ls"},
		{"mcp", "--identity", "missing-id"},
		{"mcp", "--identity", ""},
	} {
		stdout, stderr, exit := runMCPEntry(t, root, config, state, args)
		if exit != 2 || len(stdout) != 0 || len(stderr) == 0 {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q (want exit=2, empty stdout, non-empty stderr)", args, exit, stdout, stderr)
		}
	}

	// Help text goes to stderr with zero stdout bytes.
	for _, args := range [][]string{{"mcp", "--help"}, {"mcp", "-h"}} {
		stdout, stderr, exit := runMCPEntry(t, root, config, state, args)
		if exit != 0 || len(stdout) != 0 || !bytes.Contains(stderr, []byte("Usage:")) {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q (want exit=0, empty stdout, help on stderr)", args, exit, stdout, stderr)
		}
	}

	// Broken stdout pipe must cause prompt non-zero exit while stdin stays open.
	testMCPBrokenStdoutExit(t, root, config, state)

	// mesh mcp identity create/ls remain under mesh mcp.
	createOut, createErr, createExit := runMCPEntry(t, root, config, state, []string{"mcp", "identity", "create", "codex", "--json"})
	if createExit != 0 || !bytes.Contains(createOut, []byte(`"codex"`)) {
		t.Fatalf("mesh mcp identity create: exit=%d stdout=%q stderr=%q", createExit, createOut, createErr)
	}
	listOut, listErr, listExit := runMCPEntry(t, root, config, state, []string{"mcp", "identity", "ls", "--json"})
	if listExit != 0 || !bytes.Contains(listOut, []byte(`"codex"`)) {
		t.Fatalf("mesh mcp identity ls: exit=%d stdout=%q stderr=%q", listExit, listOut, listErr)
	}

	// Clean stdio child handshake with the Go SDK client (without and with --identity).
	for _, mcpArgs := range [][]string{{"mcp"}, {"mcp", "--identity", "codex"}} {
		session, stderr := startMCPEntrySDKClient(t, root, config, state, mcpArgs)
		listed, err := session.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatalf("%v ListTools: %v (stderr=%q)", mcpArgs, err, stderr.String())
		}
		got := toolNames(listed.Tools)
		want := []string{"mesh_hosts", "mesh_jobs", "mesh_run", "mesh_sessions"}
		if !slices.Equal(got, want) {
			t.Fatalf("%v tools = %v, want %v", mcpArgs, got, want)
		}
		res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name:      "mesh_hosts",
			Arguments: map[string]any{"cached": true},
		})
		if err != nil || res.IsError {
			t.Fatalf("%v mesh_hosts(cached): res=%+v err=%v", mcpArgs, res, err)
		}
		if err := session.Close(); err != nil {
			t.Fatalf("%v close: %v (stderr=%q)", mcpArgs, err, stderr.String())
		}
	}
}

func TestMCPSDKChildLifecycleAndControls(t *testing.T) {
	meshBin := buildMeshTestBinary(t)
	root, err := os.MkdirTemp("/tmp", "mesh-mcp-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	localEnv, localHostID := startIsolatedDaemon(t, meshBin, filepath.Join(root, "local"), 0)
	remotePort := reserveLoopbackPort(t)
	remoteEnv, remoteHostID := startIsolatedDaemon(t, meshBin, filepath.Join(root, "remote"), remotePort)

	// Approve local device on remote daemon and save remote host in local hosts.json.
	remoteState := envValue(remoteEnv, "MESH_STATE_DIR")
	localConfig := envValue(localEnv, "MESH_CONFIG_DIR")
	if err := identity.ApproveDevice(t.Context(), remoteState, localHostID); err != nil {
		t.Fatalf("approve local device on remote daemon: %v", err)
	}
	writeTestHostsJSON(t, localConfig, []cli.HostRecord{{
		ID:           remoteHostID,
		MeshIdentity: remoteHostID,
		Endpoint:     fmt.Sprintf("ws://127.0.0.1:%d/mesh", remotePort),
	}})

	// Create two local application identities: alice and bob.
	mustRunMeshJSON(t, meshBin, localEnv, "mcp", "identity", "create", "alice", "--json")
	mustRunMeshJSON(t, meshBin, localEnv, "mcp", "identity", "create", "bob", "--json")

	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	localCtxA := openTestContext(t, meshBin, localEnv, localHostID, "alice", "ctx-local-a", workDir)
	localCtxB := openTestContext(t, meshBin, localEnv, localHostID, "alice", "ctx-local-b", workDir)
	remoteCtx := openTestContext(t, meshBin, localEnv, remoteHostID, "alice", "ctx-remote-a", workDir)

	// Seed 5 keyed jobs in localCtxA and 1 in localCtxB to prove contextual pagination.
	wantJobHandles := make([]string, 0, 5)
	for i := range 5 {
		key := fmt.Sprintf("page-job-%d", i)
		created := mustRunMeshJSON(t, meshBin, localEnv,
			"session", "create",
			"--host", localHostID,
			"--identity", "alice",
			"--context", localCtxA,
			"--request-key", key,
			"--kind", "pipe",
			"--cwd", workDir,
			"--json",
			"--", "/bin/sh", "-c", fmt.Sprintf("echo job-%d; exit %d", i, i%2),
		)
		data := mustMap(t, created["data"])
		rec := data
		if nested, ok := data["receipt"].(map[string]any); ok {
			rec = nested
		}
		sid := rec["sessionId"].(string)
		inst := rec["instance"].(string)
		handle, err := meshmcp.FormatJobHandle(localHostID, sid, inst)
		if err != nil {
			t.Fatal(err)
		}
		wantJobHandles = append(wantJobHandles, handle)
		mustRunMeshJSON(t, meshBin, localEnv,
			"session", "wait", "--host", localHostID, "--identity", "alice", "--context", localCtxA,
			"--instance", inst, sid, "--json",
		)
	}
	otherCreated := mustRunMeshJSON(t, meshBin, localEnv,
		"session", "create",
		"--host", localHostID,
		"--identity", "alice",
		"--context", localCtxB,
		"--request-key", "other-ctx-job",
		"--kind", "pipe",
		"--cwd", workDir,
		"--json",
		"--", "/bin/sh", "-c", "echo other",
	)
	otherData := mustMap(t, otherCreated["data"])
	otherRec := otherData
	if nested, ok := otherData["receipt"].(map[string]any); ok {
		otherRec = nested
	}
	otherHandle, err := meshmcp.FormatJobHandle(localHostID, otherRec["sessionId"].(string), otherRec["instance"].(string))
	if err != nil {
		t.Fatal(err)
	}
	mustRunMeshJSON(t, meshBin, localEnv,
		"session", "wait", "--host", localHostID, "--identity", "alice", "--context", localCtxB,
		"--instance", otherRec["instance"].(string), otherRec["sessionId"].(string), "--json",
	)

	// Start real `mesh mcp --identity alice` child via Go SDK CommandTransport.
	aliceSession, aliceStderr := startMeshBinarySDKClient(t, meshBin, localEnv, "--identity", "alice")
	t.Cleanup(func() { _ = aliceSession.Close() })

	// 1. Handshake & exact 4 tools.
	listed, err := aliceSession.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v (stderr=%q)", err, aliceStderr.String())
	}
	if got := toolNames(listed.Tools); !slices.Equal(got, []string{"mesh_hosts", "mesh_jobs", "mesh_run", "mesh_sessions"}) {
		t.Fatalf("tools = %v", got)
	}

	// 2. Malformed calls: unknown tool, extra credential argument, bad handle, both command+argv.
	if _, err := aliceSession.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "mesh_exec", Arguments: map[string]any{}}); err == nil {
		t.Fatal("retired tool mesh_exec unexpectedly succeeded")
	}
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"credential_arg_rejected", "mesh_run", map[string]any{"context": localCtxA, "command": "true", "identity": "bob"}},
		{"malformed_context", "mesh_run", map[string]any{"context": "bad", "command": "true"}},
		{"both_cmd_and_argv", "mesh_run", map[string]any{"context": localCtxA, "command": "true", "argv": []string{"/bin/true"}}},
	} {
		res, err := aliceSession.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
		if err == nil && !res.IsError {
			t.Fatalf("%s unexpectedly succeeded: %+v", tc.name, res)
		}
	}

	// 3. mesh_hosts and mesh_sessions over both local and remote daemons.
	hostsEnv := callToolOK(t, aliceSession, "mesh_hosts", map[string]any{})
	hostsData := mustMap(t, hostsEnv.Data)
	hostsList := hostsData["hosts"].([]any)
	if len(hostsList) != 2 {
		t.Fatalf("mesh_hosts count = %d, want 2: %+v", len(hostsList), hostsList)
	}
	for _, hostID := range []string{localHostID, remoteHostID} {
		sessEnv := callToolOK(t, aliceSession, "mesh_sessions", map[string]any{"host": hostID, "all": true})
		if mustMap(t, sessEnv.Data)["hostId"] != hostID {
			t.Fatalf("mesh_sessions hostId mismatch: %+v", sessEnv.Data)
		}
	}

	// 4. Contextual pagination with mesh_jobs compared against underlying execution.list control.
	pagedHandles := pageMCPJobs(t, aliceSession, localCtxA, 2)
	if len(pagedHandles) != 5 {
		t.Fatalf("paged mesh_jobs count = %d (%v), want 5", len(pagedHandles), pagedHandles)
	}
	if slices.Contains(pagedHandles, otherHandle) {
		t.Fatalf("context B job %s leaked into context A pagination: %v", otherHandle, pagedHandles)
	}
	directHandles := listExecutionControlJobs(t, envValue(localEnv, "MESH_STATE_DIR"), localConfig, localHostID, "alice", localCtxA)
	if !slices.Equal(pagedHandles, directHandles) {
		t.Fatalf("mesh_jobs pagination = %v, direct execution.list = %v", pagedHandles, directHandles)
	}
	for _, want := range wantJobHandles {
		if !slices.Contains(pagedHandles, want) {
			t.Fatalf("missing expected job %s in %v", want, pagedHandles)
		}
	}

	// 5. Bounded mesh_run (UTF-8, binary truncation, control escaping, timeout) on both local and remote.
	for _, target := range []struct {
		label string
		ctx   string
	}{{"local", localCtxA}, {"remote", remoteCtx}} {
		runEnv := callToolOK(t, aliceSession, "mesh_run", map[string]any{
			"context": target.ctx,
			"command": "printf 'out\\033[2J'; printf err >&2; exit 3",
		})
		runData := mustMap(t, runEnv.Data)
		if runData["state"] != meshmcp.RunStateExited {
			t.Fatalf("%s run state = %v", target.label, runData)
		}
		term := mustMap(t, runData["termination"])
		if term["kind"] != "exit" || int(term["code"].(float64)) != 3 {
			t.Fatalf("%s termination = %v", target.label, term)
		}

		// Binary output bounded to 64 bytes with totalBytes preserved.
		binEnv := callToolOK(t, aliceSession, "mesh_run", map[string]any{
			"context":      target.ctx,
			"command":      "head -c 512 /dev/urandom",
			"output_bytes": 64,
		})
		binOut := mustMap(t, mustMap(t, binEnv.Data)["stdout"])
		if binOut["encoding"] != "base64" || !binOut["truncated"].(bool) || int(binOut["totalBytes"].(float64)) != 512 {
			t.Fatalf("%s binary bounded output = %+v", target.label, binOut)
		}
		decoded, err := base64.StdEncoding.DecodeString(binOut["data"].(string))
		if err != nil || len(decoded) != 64 {
			t.Fatalf("%s decoded len = %d err=%v", target.label, len(decoded), err)
		}

		// Timeout stops the command and reports timed_out.
		toEnv := callToolOK(t, aliceSession, "mesh_run", map[string]any{
			"context":    target.ctx,
			"command":    "exec sleep 30",
			"timeout_ms": 250,
		})
		if mustMap(t, toEnv.Data)["state"] != meshmcp.RunStateTimedOut {
			t.Fatalf("%s timeout state = %+v", target.label, toEnv.Data)
		}
	}

	// 6. Cancellation via SDK notifications/cancelled kills the running process group.
	cancelPIDFile := filepath.Join(workDir, "cancel.pid")
	cancelCtx, cancelCall := context.WithCancel(t.Context())
	cancelDone := make(chan error, 1)
	go func() {
		_, err := aliceSession.CallTool(cancelCtx, &sdkmcp.CallToolParams{
			Name: "mesh_run",
			Arguments: map[string]any{
				"context":    remoteCtx,
				"command":    fmt.Sprintf("echo $$ > %s; exec sleep 30", cancelPIDFile),
				"timeout_ms": 30000,
			},
		})
		cancelDone <- err
	}()
	cancelPID := waitForPIDFile(t, cancelPIDFile)
	cancelCall()
	select {
	case err := <-cancelDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled CallTool err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled mesh_run did not return")
	}
	waitForPIDGone(t, cancelPID)

	// 7. Identity isolation & revocation:
	// 7a. Without --identity, mesh_run and contextual mesh_jobs return usage.invalid.
	anonSession, _ := startMeshBinarySDKClient(t, meshBin, localEnv)
	t.Cleanup(func() { _ = anonSession.Close() })
	assertToolErrorCode(t, anonSession, "mesh_run", map[string]any{"context": localCtxA, "command": "true"}, agentapi.UsageInvalid)
	assertToolErrorCode(t, anonSession, "mesh_jobs", map[string]any{"context": localCtxA}, agentapi.UsageInvalid)

	// 7b. Separate identity bob cannot access alice's context.
	bobSession, _ := startMeshBinarySDKClient(t, meshBin, localEnv, "--identity", "bob")
	t.Cleanup(func() { _ = bobSession.Close() })
	assertToolErrorCode(t, bobSession, "mesh_run", map[string]any{"context": localCtxA, "command": "true"}, agentapi.ContextNotFound)

	// 7c. Revoking the client device grant on the remote daemon denies subsequent remote calls.
	if err := identity.RevokeDevice(t.Context(), remoteState, localHostID); err != nil {
		t.Fatalf("revoke device: %v", err)
	}
	waitUntilRemoteRevoked(t, aliceSession, remoteCtx)

	// 7d. Closing localCtxB denies further mesh_run with context.closed.
	mustRunMeshJSON(t, meshBin, localEnv, "context", "close", "--identity", "alice", localCtxB, "--json")
	assertToolErrorCode(t, aliceSession, "mesh_run", map[string]any{"context": localCtxB, "command": "true"}, agentapi.ContextClosed)

	// 8. Stdin EOF while a mesh_run is in flight cancels the child command and exits cleanly.
	eofPIDFile := filepath.Join(workDir, "eof.pid")
	eofSession, _ := startMeshBinarySDKClient(t, meshBin, localEnv, "--identity", "alice")
	go func() {
		_, _ = eofSession.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name: "mesh_run",
			Arguments: map[string]any{
				"context":    localCtxA,
				"command":    fmt.Sprintf("echo $$ > %s; exec sleep 30", eofPIDFile),
				"timeout_ms": 30000,
			},
		})
	}()
	eofPID := waitForPIDFile(t, eofPIDFile)
	if err := eofSession.Close(); err != nil {
		t.Fatalf("EOF close with in-flight run: %v", err)
	}
	waitForPIDGone(t, eofPID)

	// 9. Raw-wire duplicate JSON keys are rejected before execution.
	assertRawDuplicateKeyRejected(t, meshBin, localEnv, localCtxA, workDir)

	// 10. Raw-wire JSON-RPC batch is rejected after negotiating MCP 2025-11-25.
	assertRawBatchRejectedAfterNegotiation(t, meshBin, localEnv)

	// 11. Stdin EOF with a backpressured (full, unread) stdout response exits cleanly.
	assertBackpressuredStdoutEOFExits(t, meshBin, localEnv, localCtxA, workDir)

	// 12. Malformed frame while stdout is backpressured + stdin EOF exits non-zero promptly.
	assertMalformedFrameWithBackpressuredStdoutExits(t, meshBin, localEnv, localCtxA, workDir)

	// 13. SIGTERM with an active mesh_run and both pipes open terminates both child and command.
	assertSIGTERMStopsActiveRun(t, meshBin, localEnv, localCtxA, workDir)
}

func startRawMCPChild(t *testing.T, meshBin string, env []string, extraArgs ...string) (*exec.Cmd, io.WriteCloser, io.ReadCloser, *bytes.Buffer) {
	t.Helper()
	args := append([]string{"mcp"}, extraArgs...)
	cmd := exec.Command(meshBin, args...) //nolint:gosec // test-built binary
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = stdout.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd, stdin, stdout, &stderr
}

func handshakeRawMCPChild(t *testing.T, stdin io.Writer, scanner *bufio.Scanner) {
	t.Helper()
	initLine := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"raw","version":"1"}}}` + "\n"
	if _, err := io.WriteString(stdin, initLine); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatalf("initialize scan failed: %v", scanner.Err())
	}
	if strings.Contains(scanner.Text(), `"error"`) {
		t.Fatalf("initialize failed: %s", scanner.Text())
	}
	if _, err := io.WriteString(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`+"\n"); err != nil {
		t.Fatal(err)
	}
}

func assertRawDuplicateKeyRejected(t *testing.T, meshBin string, env []string, ctxHandle, workDir string) {
	t.Helper()
	cmd, stdin, stdout, stderr := startRawMCPChild(t, meshBin, env, "--identity", "alice")
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	handshakeRawMCPChild(t, stdin, scanner)

	marker1 := filepath.Join(workDir, "dup-cmd-1")
	marker2 := filepath.Join(workDir, "dup-cmd-2")
	line := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_run","arguments":{"context":%q,"command":%q,"command":%q}}}`+"\n",
		ctxHandle, "touch "+marker1, "touch "+marker2,
	)
	if _, err := io.WriteString(stdin, line); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatalf("duplicate key reply scan failed: %v (stderr=%q)", scanner.Err(), stderr.String())
	}
	reply := scanner.Text()
	if !strings.Contains(reply, `"isError":true`) || !strings.Contains(reply, `"usage.invalid"`) {
		t.Fatalf("expected usage.invalid error for duplicate command key, got %s", reply)
	}
	for _, marker := range []string{marker1, marker2} {
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("duplicate key command executed: %s exists", marker)
		}
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("raw child exit after duplicate key test: %v (stderr=%q)", err, stderr.String())
	}
}

func assertRawBatchRejectedAfterNegotiation(t *testing.T, meshBin string, env []string) {
	t.Helper()
	cmd, stdin, stdout, stderr := startRawMCPChild(t, meshBin, env)
	scanner := bufio.NewScanner(stdout)
	handshakeRawMCPChild(t, stdin, scanner)

	if _, err := io.WriteString(stdin, `[{"jsonrpc":"2.0","id":2,"method":"ping"}]`+"\n"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected non-zero exit when batch is sent after negotiating 2025-11-25 (stderr=%q)", stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("mesh mcp did not reject batch after negotiating 2025-11-25 (stderr=%q)", stderr.String())
	}
}

func assertBackpressuredStdoutEOFExits(t *testing.T, meshBin string, env []string, ctxHandle, workDir string) {
	t.Helper()
	cmd, stdin, stdout, stderr := startRawMCPChild(t, meshBin, env, "--identity", "alice")
	scanner := bufio.NewScanner(stdout)
	handshakeRawMCPChild(t, stdin, scanner)

	marker := filepath.Join(workDir, "bp-ran")
	// Emit 200 KiB (> OS pipe buffer) so the response write blocks on unread stdout.
	runCmd := fmt.Sprintf("touch %s && head -c 204800 /dev/zero | tr '\\0' 'a'", marker)
	line := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_run","arguments":{"context":%q,"command":%q,"output_bytes":262144}}}`+"\n",
		ctxHandle, runCmd,
	)
	if _, err := io.WriteString(stdin, line); err != nil {
		t.Fatal(err)
	}
	waitForFileExists(t, marker)
	// Give the daemon/child a brief beat to fill the stdout pipe buffer without draining stdout.
	time.Sleep(150 * time.Millisecond)

	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected exit 0 on EOF with backpressured stdout, got %v (stderr=%q)", err, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("mesh mcp hung after stdin EOF with unread 200 KiB stdout (stderr=%q)", stderr.String())
	}
	_ = stdout.Close()

	assertEOFWithPreemptWriteBackpressuredStdoutExits(t, meshBin, env, ctxHandle, workDir)
}

func assertEOFWithPreemptWriteBackpressuredStdoutExits(t *testing.T, meshBin string, env []string, ctxHandle, workDir string) {
	t.Helper()
	cmd, stdin, stdout, stderr := startRawMCPChild(t, meshBin, env, "--identity", "alice")
	scanner := bufio.NewScanner(stdout)
	handshakeRawMCPChild(t, stdin, scanner)

	marker := filepath.Join(workDir, "bp-preempt-eof")
	runCmd := fmt.Sprintf("touch %s && head -c 204800 /dev/zero | tr '\\0' 'c'", marker)
	line := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_run","arguments":{"context":%q,"command":%q,"output_bytes":262144}}}`+"\n",
		ctxHandle, runCmd,
	)
	if _, err := io.WriteString(stdin, line); err != nil {
		t.Fatal(err)
	}
	waitForFileExists(t, marker)
	time.Sleep(150 * time.Millisecond)

	// Force the SDK's read loop to issue a synchronous error write while stdout is full,
	// then close stdin and verify the child still exits 0 promptly.
	if _, err := io.WriteString(stdin, `{"jsonrpc":"2.0","id":3,"method":"notifications/cancelled","params":"bad"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected exit 0 on EOF during blocked preempt write, got %v (stderr=%q)", err, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("mesh mcp hung after stdin EOF during blocked preempt write (stderr=%q)", stderr.String())
	}
	_ = stdout.Close()
}

type malformedBackpressureCase struct {
	name            string
	frame           string
	closeStdin      bool
	allowBrokenPipe bool
}

func assertMalformedFrameWithBackpressuredStdoutExits(t *testing.T, meshBin string, env []string, ctxHandle, workDir string) {
	t.Helper()
	cases := []malformedBackpressureCase{
		{name: "invalid_json", frame: "{not-valid-json\n", closeStdin: true},
		{name: "trailing_space_separator", frame: `{"jsonrpc":"2.0","id":3,"method":"ping"} ` + "\n", closeStdin: true},
		{name: "invalid_jsonrpc_stdin_open", frame: `{"jsonrpc":"1.0","id":3,"method":"ping"}` + "\n", closeStdin: false},
		{name: "leading_nbsp_stdin_open", frame: "\u00a0" + `{"jsonrpc":"2.0","id":3,"method":"ping"}` + "\n", closeStdin: false},
		{name: "malformed_prefix_no_newline_stdin_open", frame: "{not-json", closeStdin: false},
		{name: "coalesced_bad_with_trailing_bytes", frame: "{bad\n" + strings.Repeat("x", 8192), closeStdin: true, allowBrokenPipe: true},
	}
	for _, tc := range cases {
		runMalformedFrameBackpressureCase(t, meshBin, env, ctxHandle, workDir, tc)
	}
}

func runMalformedFrameBackpressureCase(t *testing.T, meshBin string, env []string, ctxHandle, workDir string, tc malformedBackpressureCase) {
	t.Helper()
	cmd, stdin, stdout, stderr := startRawMCPChild(t, meshBin, env, "--identity", "alice")
	scanner := bufio.NewScanner(stdout)
	handshakeRawMCPChild(t, stdin, scanner)

	marker := filepath.Join(workDir, "bp-malformed-"+tc.name)
	runCmd := fmt.Sprintf("touch %s && head -c 204800 /dev/zero | tr '\\0' 'b'", marker)
	line := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_run","arguments":{"context":%q,"command":%q,"output_bytes":262144}}}`+"\n",
		ctxHandle, runCmd,
	)
	if _, err := io.WriteString(stdin, line); err != nil {
		t.Fatal(err)
	}
	waitForFileExists(t, marker)
	time.Sleep(150 * time.Millisecond)

	_, writeErr := io.WriteString(stdin, tc.frame)
	if writeErr != nil && (!tc.allowBrokenPipe || (!errors.Is(writeErr, syscall.EPIPE) && !errors.Is(writeErr, io.ErrClosedPipe))) {
		t.Fatal(writeErr)
	}
	if tc.closeStdin {
		_ = stdin.Close()
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("%s: expected non-zero exit after bad frame with backpressured stdout (stderr=%q)", tc.name, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: mesh mcp hung after bad frame with unread 200 KiB stdout (stderr=%q)", tc.name, stderr.String())
	}
	_ = stdin.Close()
	_ = stdout.Close()
}

func assertSIGTERMStopsActiveRun(t *testing.T, meshBin string, env []string, ctxHandle, workDir string) {
	t.Helper()
	cmd, stdin, stdout, stderr := startRawMCPChild(t, meshBin, env, "--identity", "alice")
	scanner := bufio.NewScanner(stdout)
	handshakeRawMCPChild(t, stdin, scanner)

	pidFile := filepath.Join(workDir, "sigterm.pid")
	line := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_run","arguments":{"context":%q,"command":%q,"timeout_ms":30000}}}`+"\n",
		ctxHandle, fmt.Sprintf("echo $$ > %s; exec sleep 30", pidFile),
	)
	if _, err := io.WriteString(stdin, line); err != nil {
		t.Fatal(err)
	}
	pid := waitForPIDFile(t, pidFile)

	// Send SIGTERM while leaving both stdin and stdout pipes open.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("mesh mcp stayed alive after SIGTERM with active run (stderr=%q)", stderr.String())
	}
	waitForPIDGone(t, pid)
	_ = stdin.Close()
	_ = stdout.Close()
}

func waitForFileExists(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func buildMeshTestBinary(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "mesh")
	cmd := exec.Command("go", "build", "-o", out, ".") //nolint:gosec // build the package under test into a test-owned temp path
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build mesh binary: %v\n%s", err, output)
	}
	return out
}

func reserveLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func startIsolatedDaemon(t *testing.T, meshBin, dir string, port int) ([]string, string) {
	t.Helper()
	cfg := filepath.Join(dir, "config")
	state := filepath.Join(dir, "state")
	for _, p := range []string{cfg, state} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := append(testenv.ForProcess(dir), "MESH_CONFIG_DIR="+cfg, "MESH_STATE_DIR="+state, "SHELL=/bin/sh")
	args := []string{"daemon", "--tailnet-port", strconv.Itoa(port), "--ssh-port", "0"}
	if port > 0 {
		binDir := filepath.Join(dir, "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		fakeTS := filepath.Join(binDir, "tailscale")
		script := "#!/bin/sh\ncat <<'EOF'\n{\"BackendState\":\"Running\",\"Self\":{\"DNSName\":\"remote.fixture.test.\",\"HostName\":\"remote\",\"TailscaleIPs\":[\"127.0.0.1\"],\"Online\":true},\"Peer\":{}}\nEOF\n"
		if err := os.WriteFile(fakeTS, []byte(script), 0o700); err != nil { //nolint:gosec // isolated executable fixture script in test temp dir
			t.Fatal(err)
		}
		env = setEnvVar(env, "PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	logPath := filepath.Join(dir, "daemon.log")
	logFile, err := os.Create(logPath) //nolint:gosec // test-owned daemon log path under temp dir
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(meshBin, args...) //nolint:gosec // freshly built test mesh binary with isolated env
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatal(err)
	}
	_ = logFile.Close()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
	})
	sock := filepath.Join(state, "daemon.sock")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sock); err == nil {
			if host, err := identity.Load(state); err == nil && host.ID != "" {
				if port == 0 || loopbackListening(port) {
					return env, host.ID
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	logBytes, _ := os.ReadFile(logPath) //nolint:gosec // test-owned daemon log path under temp dir
	t.Fatalf("daemon in %s did not start: %s", dir, string(logBytes))
	return nil, ""
}

func loopbackListening(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			out = append(out, prefix+value)
			replaced = true
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if v, ok := strings.CutPrefix(entry, prefix); ok {
			return v
		}
	}
	return ""
}

func writeTestHostsJSON(t *testing.T, configDir string, hosts []cli.HostRecord) {
	t.Helper()
	payload, err := json.Marshal(struct {
		Version int              `json:"version"`
		Hosts   []cli.HostRecord `json:"hosts"`
	}{Version: 1, Hosts: hosts})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "hosts.json"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustRunMeshJSON(t *testing.T, meshBin string, env []string, args ...string) map[string]any {
	t.Helper()
	cmd := exec.Command(meshBin, args...) //nolint:gosec // freshly built test mesh binary with isolated env
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("mesh %v failed: %v\nstdout=%s\nstderr=%s", args, err, stdout.String(), stderr.String())
	}
	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("mesh %v invalid JSON %q: %v", args, stdout.String(), err)
	}
	if out["status"] != string(agentapi.StatusOK) {
		t.Fatalf("mesh %v status = %v (stdout=%s)", args, out["status"], stdout.String())
	}
	return out
}

func openTestContext(t *testing.T, meshBin string, env []string, hostID, idName, key, cwd string) string {
	t.Helper()
	out := mustRunMeshJSON(t, meshBin, env,
		"context", "open",
		"--host", hostID,
		"--identity", idName,
		"--request-key", key,
		"--cwd", cwd,
		"--shell", "sh",
		"--timeout", "30s",
		"--json",
	)
	return mustMap(t, out["data"])["handle"].(string)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if err != nil {
		return n, fmt.Errorf("sync buffer write: %w", err)
	}
	return n, nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startMeshBinarySDKClient(t *testing.T, meshBin string, env []string, extraArgs ...string) (*sdkmcp.ClientSession, *syncBuffer) {
	t.Helper()
	args := append([]string{"mcp"}, extraArgs...)
	cmd := exec.Command(meshBin, args...) //nolint:gosec // freshly built test mesh binary with isolated env
	cmd.Env = env
	stderr := &syncBuffer{}
	cmd.Stderr = stderr
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "mesh-test-sdk", Version: "1.0"}, nil)
	session, err := client.Connect(t.Context(), &sdkmcp.CommandTransport{Command: cmd, TerminateDuration: 3 * time.Second}, nil)
	if err != nil {
		t.Fatalf("connect mesh mcp %v: %v (stderr=%q)", extraArgs, err, stderr.String())
	}
	return session, stderr
}

func startMCPEntrySDKClient(t *testing.T, root, config, state string, args []string) (*sdkmcp.ClientSession, *syncBuffer) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run=^TestMCPEntryStdoutCleanliness$") //nolint:gosec // isolated current test executable
	cmd.Env = append(testenv.ForProcess(root), "MESH_TEST_MCP_ARGS="+string(encoded), "MESH_CONFIG_DIR="+config, "MESH_STATE_DIR="+state)
	stderr := &syncBuffer{}
	cmd.Stderr = stderr
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "mesh-entry-sdk", Version: "1.0"}, nil)
	session, err := client.Connect(t.Context(), &sdkmcp.CommandTransport{Command: cmd, TerminateDuration: 3 * time.Second}, nil)
	if err != nil {
		t.Fatalf("connect entry %v: %v (stderr=%q)", args, err, stderr.String())
	}
	return session, stderr
}

func toolNames(tools []*sdkmcp.Tool) []string {
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Name
	}
	slices.Sort(names)
	return names
}

func callToolOK(t *testing.T, session *sdkmcp.ClientSession, name string, args map[string]any) agentapi.Envelope {
	t.Helper()
	res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("%s(%v): res=%+v err=%v", name, args, res, err)
	}
	return decodeTestEnvelope(t, res)
}

func assertToolErrorCode(t *testing.T, session *sdkmcp.ClientSession, name string, args map[string]any, want agentapi.Code) {
	t.Helper()
	res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s(%v) protocol error = %v, want tool error %s", name, args, err, want)
	}
	if !res.IsError {
		t.Fatalf("%s(%v) succeeded, want tool error %s: %+v", name, args, want, res)
	}
	env := decodeTestEnvelope(t, res)
	if len(env.Errors) == 0 || env.Errors[0].Code != want {
		t.Fatalf("%s(%v) errors = %+v, want code %s", name, args, env.Errors, want)
	}
}

func decodeTestEnvelope(t *testing.T, res *sdkmcp.CallToolResult) agentapi.Envelope {
	t.Helper()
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

func mustMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %T (%v)", v, v)
	}
	return m
}

func pageMCPJobs(t *testing.T, session *sdkmcp.ClientSession, ctxHandle string, limit int) []string {
	t.Helper()
	var handles []string
	var cursor string
	for pages := range 20 {
		args := map[string]any{"context": ctxHandle, "all": true, "limit": limit}
		if cursor != "" {
			args["page"] = cursor
		}
		env := callToolOK(t, session, "mesh_jobs", args)
		data := mustMap(t, env.Data)
		jobs := data["jobs"].([]any)
		for _, item := range jobs {
			row := mustMap(t, item)
			if row["contextId"] != ctxHandle {
				t.Fatalf("page %d row contextId = %v, want %s", pages, row["contextId"], ctxHandle)
			}
			handles = append(handles, row["job"].(string))
		}
		next, ok := data["nextPage"].(string)
		if !ok || next == "" {
			return handles
		}
		cursor = next
	}
	t.Fatal("mesh_jobs pagination exceeded 20 pages")
	return nil
}

func listExecutionControlJobs(t *testing.T, stateDir, configDir, hostID, idName, ctxHandle string) []string {
	t.Helper()
	_, ctxID, err := protocol.ParseContextHandle(ctxHandle)
	if err != nil {
		t.Fatal(err)
	}
	credRaw, err := os.ReadFile(filepath.Join(configDir, "mcp", "identities", idName+".json")) //nolint:gosec // test-owned identity file under isolated config dir
	if err != nil {
		t.Fatal(err)
	}
	var credDoc struct {
		Credential string `json:"credential"`
	}
	if err := json.Unmarshal(credRaw, &credDoc); err != nil {
		t.Fatal(err)
	}
	stream, err := (&net.Dialer{}).DialContext(t.Context(), "unix", filepath.Join(stateDir, "daemon.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	conn, err := transport.NewStreamConn(stream)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	req := protocol.Control{
		Type:               protocol.TypeExecutionList,
		RequestID:          "direct-list",
		Caller:             protocol.CallerCredential(credDoc.Credential),
		ExecutionContext:   &protocol.ExecutionContextRequest{ContextID: ctxID},
		ExecutionListAll:   true,
		ExecutionListLimit: 100,
	}
	payload, err := req.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteFrame(protocol.Frame{Kind: protocol.KindControl, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	frame, err := conn.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := protocol.DecodeControl(frame.Payload)
	if err != nil || resp.Type != protocol.TypeExecutionListed {
		t.Fatalf("direct execution.list = %+v err=%v", resp, err)
	}
	handles := make([]string, 0, len(resp.ExecutionReceipts))
	for _, rec := range resp.ExecutionReceipts {
		h, err := meshmcp.FormatJobHandle(hostID, rec.SessionID, rec.Instance)
		if err != nil {
			t.Fatal(err)
		}
		handles = append(handles, h)
	}
	return handles
}

func waitUntilRemoteRevoked(t *testing.T, session *sdkmcp.ClientSession, remoteCtx string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name:      "mesh_jobs",
			Arguments: map[string]any{"context": remoteCtx},
		})
		if err == nil && res.IsError {
			env := decodeTestEnvelope(t, res)
			if len(env.Errors) > 0 && (env.Errors[0].Code == agentapi.HostAuthenticationFailed || env.Errors[0].Code == agentapi.AccessDenied || env.Errors[0].Code == agentapi.HostUnreachable) {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("revoked remote device grant still allowed mesh_jobs")
}

func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path) //nolint:gosec // test-owned pid file under temp dir
		if err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", path)
	return 0
}

func waitForPIDGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("process %d survived cancellation/EOF", pid)
}

func runMCPEntry(t *testing.T, root, config, state string, args []string) ([]byte, []byte, int) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	command := &exec.Cmd{Path: binary, Args: []string{binary, "-test.run=^TestMCPEntryStdoutCleanliness$"}}
	t.Cleanup(func() {
		if command.Process != nil {
			_ = command.Process.Kill()
		}
	})
	command.Env = append(testenv.ForProcess(root), "MESH_TEST_MCP_ARGS="+string(encoded), "MESH_CONFIG_DIR="+config, "MESH_STATE_DIR="+state)
	command.Stdin = strings.NewReader("")
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err == nil {
		return output, stderr.Bytes(), 0
	}
	var exited *exec.ExitError
	if !errors.As(err, &exited) {
		t.Fatal(err)
	}
	return output, stderr.Bytes(), exited.ExitCode()
}

func testMCPBrokenStdoutExit(t *testing.T, root, config, state string) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal([]string{"mcp"})
	cmd := &exec.Cmd{Path: binary, Args: []string{binary, "-test.run=^TestMCPEntryStdoutCleanliness$"}}
	cmd.Env = append(testenv.ForProcess(root), "MESH_TEST_MCP_ARGS="+string(encoded), "MESH_CONFIG_DIR="+config, "MESH_STATE_DIR="+state)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	_ = stdout.Close()
	line := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"broken","version":"1"}}}` + "\n"
	_, _ = stdin.Write([]byte(line))
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case waitErr := <-done:
		if waitErr == nil {
			t.Fatal("expected non-zero exit on broken stdout pipe")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("mesh mcp stayed blocked on stdin after stdout pipe broke (stderr=%q)", stderr.String())
	}
}
