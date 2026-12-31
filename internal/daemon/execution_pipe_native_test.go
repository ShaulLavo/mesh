package daemon

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/session/execution"
	"github.com/shaul/mesh/internal/worker"
)

const pipeNativeFixture = "MESH_PIPE_NATIVE_FIXTURE"

// inlineExpiryFixture holds the reply until the actual wait context expires.
const inlineExpiryFixture = "MESH_PIPE_NATIVE_INLINE_EXPIRY"

// inlineWaitGateFixture names a directory: after each inline wait that
// answered, the fixture daemon creates "paused" in it and waits for "resume".
const inlineWaitGateFixture = "MESH_PIPE_NATIVE_INLINE_WAIT_GATE"

// inlinePageGateFixture names a directory: between two inline pages the
// fixture daemon creates "paused" in it and waits for "resume".
const inlinePageGateFixture = "MESH_PIPE_NATIVE_INLINE_PAGE_GATE"

func awaitInlineExpiry(wait context.Context) {
	select {
	case <-wait.Done():
		if !errors.Is(wait.Err(), context.DeadlineExceeded) {
			panic(fmt.Sprintf("expected inline wait deadline, got %v", wait.Err()))
		}
	case <-time.After(testHangCap):
		panic("inline wait context did not expire")
	}
}

func holdInlineGate(dir string) {
	_ = os.WriteFile(filepath.Join(dir, "paused"), nil, 0o600) //nolint:gosec // dir is the test's own temporary directory, passed to its fixture daemon
	deadline := time.Now().Add(testHangCap)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "resume")); err == nil { //nolint:gosec // dir is the test's own temporary directory, passed to its fixture daemon
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func runNativePipeDaemon(role string, args []string) error {
	if len(args) == 6 && args[0] == "session-worker" && args[1] == worker.StandbyFlag {
		return runNativeStandbyWorker(args[3], args[5])
	}
	if len(args) != 0 && args[0] == "session-worker" {
		return runNativePipeWorker(args[1:])
	}
	if os.Getenv(inlineExpiryFixture) != "" {
		inlinePageBudget = testHangCap
		inlineAfterWait = awaitInlineExpiry
	}
	if gate := os.Getenv(inlineWaitGateFixture); gate != "" {
		inlineAfterWait = func(context.Context) { holdInlineGate(gate) }
	}
	if gate := os.Getenv(inlinePageGateFixture); gate != "" {
		inlineBetweenPages = func() { holdInlineGate(gate) }
	}
	// The fixture's workers are this race-instrumented test binary, which can
	// take longer than a production worker's readiness budget to publish on a
	// loaded machine, so a launch here waits up to the hang cap.
	opts := defaultRunOptions()
	// The periodic reconcile also settles jobs, and syncs their receipts while
	// it holds the journal lock. On a slow disk a request beside it is answered
	// state.unavailable, so here only a test's own requests use the journal.
	opts.reconcileInterval = time.Hour
	opts.launch = func(cfg worker.LaunchConfig) (worker.Launched, error) {
		cfg.ReadyTimeout = testHangCap
		return worker.LaunchDetached(context.Background(), cfg)
	}
	// The fixture's own workers handle the standby handoff, so it keeps one.
	return run(context.Background(), Config{StateDir: filepath.Join(role, "state"), ConfigDir: filepath.Join(role, "config"), SpawnHelpers: true}, opts)
}

// runNativeStandbyWorker is the fixture's standby: the same handoff as the
// real one, then the fixture's own worker.
func runNativeStandbyWorker(id, dir string) error {
	launch, err := worker.AwaitStandbyLaunch(worker.StandbyHandoff(), id, dir)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("fixture standby: %w", err)
	}
	if err := launch.Apply(dir); err != nil {
		return fmt.Errorf("fixture standby: %w", err)
	}
	marker := filepath.Join(os.Getenv(pipeNativeFixture), "standby-"+id)
	if err := os.WriteFile(marker, nil, 0o600); err != nil { //nolint:gosec // the fixture's own root, from its own environment
		return fmt.Errorf("fixture standby: %w", err)
	}
	if err := launch.Accept(); err != nil {
		return fmt.Errorf("fixture standby: %w", err)
	}
	return runNativePipeWorker(launch.Args[1:])
}

func runNativePipeWorker(args []string) error {
	options := flag.NewFlagSet("pipe worker", flag.ContinueOnError)
	cfg, b := worker.Config{}, execution.Binding{Host: os.Getenv(worker.MeshHostIDVariable)}
	options.StringVar(&cfg.ID, "id", "", "")
	options.StringVar(&cfg.Dir, "dir", "", "")
	options.IntVar(&cfg.Cols, "cols", 0, "")
	options.IntVar(&cfg.Rows, "rows", 0, "")
	options.StringVar(&cfg.Label, "label", "", "")
	options.StringVar(&cfg.Cwd, "request-cwd", "", "")
	options.StringVar(&b.Reservation.Instance, "instance", "", "")
	options.StringVar(&b.Reservation.BootID, "boot", "", "")
	options.StringVar(&b.RequestHash, "request-hash", "", "")
	options.StringVar(&b.LaunchDigest, "launch-digest", "", "")
	options.StringVar(&b.Kind, "execution-kind", "", "")
	options.StringVar(&b.Stdin, "execution-stdin", "", "")
	var purpose, imageHint string
	options.StringVar(&purpose, "purpose", "", "")
	options.StringVar(&imageHint, "image-hint", "", "")
	if err := options.Parse(args); err != nil {
		return fmt.Errorf("parse fixture worker: %w", err)
	}
	release.AdoptDigestHint(imageHint)
	b.Reservation.ID = cfg.ID
	b.Reservation.Purpose = execution.PurposeForKind(b.Kind)
	if string(b.Reservation.Purpose) != purpose {
		return fmt.Errorf("fixture worker: unexpected purpose %q", purpose)
	}
	cfg.Reservation, cfg.Execution, cfg.Command = &b.Reservation, &b, options.Args()
	_, err := worker.Run(cfg)
	return executionBoundaryError("run native fixture worker", err)
}

type nativePipeDaemon struct {
	root, state, sessions, executable string
	cmd                               *exec.Cmd
	log                               *os.File
	extraEnv                          []string
}

func newNativePipeDaemon(t *testing.T, extraEnv ...string) *nativePipeDaemon {
	t.Helper()
	root := compactSocketTempDir(t)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(state, "s"), 0700); err != nil {
		t.Fatal(err)
	}
	f := &nativePipeDaemon{root: root, state: state, sessions: filepath.Join(state, "s"), executable: bin, extraEnv: extraEnv}
	t.Cleanup(func() { f.dumpLogsOnFailure(t) })
	t.Cleanup(func() {
		f.stop(t)
		f.stopWorkers(t)
	})
	f.start(t)
	return f
}

// dumpLogsOnFailure shows the daemon's and every worker's log when the test
// failed, before the fixture root is removed.
func (f *nativePipeDaemon) dumpLogsOnFailure(t *testing.T) {
	if !t.Failed() {
		return
	}
	logs, _ := filepath.Glob(filepath.Join(f.sessions, "*", "worker.log"))
	for _, path := range append([]string{filepath.Join(f.root, "daemon.log")}, logs...) {
		if data, err := os.ReadFile(path); err == nil { //nolint:gosec // the fixture's own logs
			t.Logf("%s:\n%s", path, data)
		}
	}
}

func (f *nativePipeDaemon) env() []string {
	return append([]string{"PATH=/usr/bin:/bin", "HOME=" + f.root, "TMPDIR=" + f.root, "MESH_STATE_DIR=" + f.state, "MESH_CONFIG_DIR=" + filepath.Join(f.root, "config"), pipeNativeFixture + "=" + f.root}, f.extraEnv...)
}

func (f *nativePipeDaemon) start(t *testing.T) {
	t.Helper()
	var err error
	f.log, err = os.OpenFile(filepath.Join(f.root, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.cmd = exec.Command(f.executable) //nolint:gosec // run this same test binary as the isolated daemon
	f.cmd.Env = f.env()
	f.cmd.Stdout, f.cmd.Stderr = f.log, f.log
	if err := f.cmd.Start(); err != nil {
		_ = f.log.Close()
		f.cmd = nil
		t.Fatal(err)
	}
	pipeEventually(t, func() bool {
		reply, err := f.exchange(protocol.Control{Type: protocol.TypeHostInfo, RequestID: "ready"})
		return err == nil && reply.Host != nil
	})
}

func (f *nativePipeDaemon) stop(t *testing.T) {
	t.Helper()
	if f.cmd == nil {
		return
	}
	if err := f.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Error(err)
	}
	_ = f.cmd.Wait()
	_ = f.log.Close()
	f.cmd = nil
}

func (f *nativePipeDaemon) stopWorkers(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(f.sessions)
	if err != nil {
		t.Error(err)
		return
	}
	for _, entry := range entries {
		f.stopWorker(t, entry.Name())
	}
}

func (f *nativePipeDaemon) stopWorker(t *testing.T, id string) {
	t.Helper()
	dir := filepath.Join(f.sessions, id)
	meta, err := worker.ReadMeta(dir)
	if err != nil || meta.Reservation == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), testHangCap)
	defer cancel()
	req := protocol.Control{Type: protocol.TypeExecutionKill, RequestID: "cleanup", SessionID: id, Instance: meta.Reservation.Instance}
	_, _ = worker.ExchangeExecution(ctx, f.sessions, req)
	pipeEventually(t, func() bool {
		_, err := os.Lstat(paths.Socket(dir))
		return errors.Is(err, os.ErrNotExist)
	})
}

// exchange gives a reply time for a worker launch plus the request's own wait
// and page budgets, so only a hung daemon reaches its deadline.
func (f *nativePipeDaemon) exchange(req protocol.Control) (protocol.Control, error) {
	return f.exchangeUntil(req, time.Now().Add(2*testHangCap))
}

func (f *nativePipeDaemon) exchangeUntil(req protocol.Control, deadline time.Time) (protocol.Control, error) {
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.Dial("unix", SocketPath(f.state))
	if err != nil {
		return protocol.Control{}, fmt.Errorf("dial native pipe daemon: %w", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(deadline)
	if err := protocol.NewWriter(conn).WriteControlMsg(req); err != nil {
		return protocol.Control{}, fmt.Errorf("write native pipe control: %w", err)
	}
	return readPipeControl(protocol.NewReader(conn))
}

func readPipeControl(reader *protocol.Reader) (protocol.Control, error) {
	frame, err := reader.ReadFrame()
	if err != nil {
		return protocol.Control{}, fmt.Errorf("read native pipe control: %w", err)
	}
	if frame.Kind != protocol.KindControl {
		return protocol.Control{}, fmt.Errorf("native pipe: expected control, got %v", frame.Kind)
	}
	reply, err := protocol.DecodeControl(frame.Payload)
	return reply, executionBoundaryError("decode native pipe control", err)
}

func (f *nativePipeDaemon) request(t *testing.T, req protocol.Control) protocol.Control {
	t.Helper()
	reply, err := f.exchange(req)
	if err != nil || reply.Type == protocol.TypeError {
		t.Fatalf("%s: %+v, %v", req.Type, reply, err)
	}
	return reply
}

// readLogs returns the page an execution.logs request reads.
func (f *nativePipeDaemon) readLogs(t *testing.T, req protocol.Control) *protocol.ExecutionPage {
	t.Helper()
	return f.pollLogs(t, req, func(*protocol.ExecutionPage) bool { return true })
}

// pollLogs reads an execution.logs page until done accepts it. It reads
// again after a state.unavailable error, the retryable reply to a lock that
// stayed busy past its wait, which a loaded host gives whenever a durable
// write holds that lock long enough. A read changes nothing, so asking again
// is safe. Any other error, or a success without a page, fails at once. One
// deadline bounds every read, the one in flight included.
func (f *nativePipeDaemon) pollLogs(t *testing.T, req protocol.Control, done func(*protocol.ExecutionPage) bool) *protocol.ExecutionPage {
	t.Helper()
	if req.Type != protocol.TypeExecutionLogs {
		t.Fatalf("pollLogs asked for %s", req.Type)
	}
	deadline := time.Now().Add(testHangCap)
	for {
		reply, err := f.exchangeUntil(req, deadline)
		if err != nil {
			t.Fatalf("%s: %v", req.Type, err)
		}
		unavailable := reply.Type == protocol.TypeError && reply.ErrorCode == stateUnavailableCode
		if reply.Type == protocol.TypeError && !unavailable {
			t.Fatalf("%s: %+v", req.Type, reply)
		}
		if !unavailable && reply.ExecutionPage == nil {
			t.Fatalf("%s answered without a page: %+v", req.Type, reply)
		}
		if !unavailable && done(reply.ExecutionPage) {
			return reply.ExecutionPage
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not settle: last reply %+v", req.Type, reply)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func pipeEventually(t *testing.T, check func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testHangCap)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !check() {
		select {
		case <-ctx.Done():
			t.Fatal("native pipe fixture did not settle")
		case <-ticker.C:
		}
	}
}

func boundPipeRequest(kind string, job *protocol.ExecutionReceipt) protocol.Control {
	return protocol.Control{Type: kind, RequestID: "pipe-test", SessionID: job.SessionID, Instance: job.Instance}
}

func TestPipeExecutionNative(t *testing.T) {
	f := newNativePipeDaemon(t)
	req := protocol.Control{Type: protocol.TypeExecutionCreate, RequestID: "create", RequestKey: "pipe", ExecutionKind: execution.KindPipe, Stdin: execution.StdinOpen, Cwd: f.root, Command: []string{"/bin/sh", "-c", "cat; printf '\\303\\251\\000\\377' >&2; exit 7"}}
	job := f.request(t, req).ExecutionReceipt
	input := boundPipeRequest(protocol.TypeExecutionInput, job)
	offset := uint64(0)
	input.WriteKey, input.InputOffset, input.InputBytes = "bytes", &offset, []byte{0, 0xff, '\r', '\n'}
	first := f.request(t, input).InputReceipt
	f.stop(t)
	f.start(t)
	replay := f.request(t, req).ExecutionReceipt
	if replay.Instance != job.Instance || *f.request(t, input).InputReceipt != *first {
		t.Fatal("restart lost exact launch or accepted stdin")
	}
	end := uint64(len(input.InputBytes))
	eof := input
	eof.WriteKey, eof.InputOffset, eof.InputBytes, eof.InputEOF = "eof", &end, nil, true
	ack := f.request(t, eof).InputReceipt
	wait := boundPipeRequest(protocol.TypeExecutionWait, job)
	wait.TimeoutMillis = 10000
	done := f.request(t, wait)
	if done.ExecutionWait != "completed" || done.ExecutionReceipt.Result.Termination.Code == nil || *done.ExecutionReceipt.Result.Termination.Code != 7 {
		t.Fatalf("incorrect completion: %+v", done)
	}
	if retry := f.request(t, eof).InputReceipt; *retry != *ack || !retry.Closed || retry.Length != 0 {
		t.Fatalf("EOF receipt changed: %+v", retry)
	}
	assertPipeBytes(t, f, job, execution.StreamStdout, input.InputBytes)
	assertPipeBytes(t, f, job, execution.StreamStderr, []byte{0xc3, 0xa9, 0, 0xff})
}

func assertPipeBytes(t *testing.T, f *nativePipeDaemon, job *protocol.ExecutionReceipt, stream string, want []byte) {
	t.Helper()
	log := boundPipeRequest(protocol.TypeExecutionLogs, job)
	log.Stream = stream
	page := f.readLogs(t, log)
	if page == nil || !page.EOF || !bytes.Equal(page.Bytes, want) {
		t.Fatalf("stream %s = %+v, want %x", stream, page, want)
	}
}
