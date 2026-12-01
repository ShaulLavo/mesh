package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const batchDisallowedVersion = "2025-06-18"

var activeShutdownGates sync.Map // map[*sdkmcp.Server]*shutdownGate

// ServeStdio runs server over stdio using the pinned SDK's IOTransport directly
// (preserving the concrete SDK connection and negotiated protocol version rules),
// while canceling in-flight handler contexts and unblocking backpressured stdout
// writes on context cancellation (SIGINT/SIGTERM), stdin EOF, or fatal framing errors.
func ServeStdio(ctx context.Context, server *sdkmcp.Server, stdin io.ReadCloser, stdout io.Writer) error {
	shutdownCtx, cancelShutdown := context.WithCancel(ctx)
	writerCtx, cancelWriter := context.WithCancel(shutdownCtx)
	gate := newShutdownGate()
	triggerShutdown := func() {
		gate.close()
		cancelWriter()
		cancelShutdown()
	}
	defer triggerShutdown()

	activeShutdownGates.Store(server, gate)
	defer activeShutdownGates.Delete(server)

	var eofSeen atomic.Bool
	var fatalFrameSeen atomic.Bool
	pipeR, stopPump := startStdinPump(stdin, &eofSeen, &fatalFrameSeen, &gate.batchDisallowed, triggerShutdown, cancelWriter, sdkmcp.DefaultMaxLineLength)
	defer stopPump()

	writer := newCancelableWriter(writerCtx, stdout, triggerShutdown)
	transport := &sdkmcp.IOTransport{Reader: pipeR, Writer: writer}

	session, err := server.Connect(shutdownCtx, transport, nil)
	if err != nil {
		_ = writer.Close()
		return fmt.Errorf("mcp: serve stdio: %w", err)
	}

	ssClosed := make(chan error, 1)
	go func() {
		ssClosed <- session.Wait()
	}()

	select {
	case <-ctx.Done():
		triggerShutdown()
		_ = session.Close()
		<-ssClosed
		return fmt.Errorf("mcp: serve stdio: %w", ctx.Err())
	case waitErr := <-ssClosed:
		triggerShutdown()
		_ = writer.Close()
		if writeErr := writer.writeError(); writeErr != nil {
			return fmt.Errorf("mcp: serve stdio: %w", writeErr)
		}
		if waitErr != nil {
			if eofSeen.Load() && !fatalFrameSeen.Load() && errors.Is(waitErr, context.Canceled) {
				return nil
			}
			return fmt.Errorf("mcp: serve stdio: %w", waitErr)
		}
		if fatalFrameSeen.Load() {
			return errors.New("mcp: serve stdio: malformed inbound frame")
		}
		return nil
	}
}

type shutdownGate struct {
	mu              sync.Mutex
	closed          bool
	nextID          uint64
	cancels         map[uint64]context.CancelFunc
	batchDisallowed atomic.Bool
}

func newShutdownGate() *shutdownGate {
	return &shutdownGate{cancels: make(map[uint64]context.CancelFunc)}
}

func (g *shutdownGate) register(cancel context.CancelFunc) func() {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		cancel()
		return func() {}
	}
	g.nextID++
	id := g.nextID
	g.cancels[id] = cancel
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		delete(g.cancels, id)
		g.mu.Unlock()
	}
}

func (g *shutdownGate) close() {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.closed = true
	pending := g.cancels
	g.cancels = nil
	g.mu.Unlock()
	for _, cancel := range pending {
		cancel()
	}
}

func shutdownContextMiddleware(server *sdkmcp.Server) sdkmcp.Middleware {
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
			raw, ok := activeShutdownGates.Load(server)
			if !ok {
				return next(ctx, method, req)
			}
			gate := raw.(*shutdownGate)
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			unregister := gate.register(cancel)
			defer unregister()
			res, err := next(callCtx, method, req)
			if err == nil && method == "initialize" {
				if initRes, ok := res.(*sdkmcp.InitializeResult); ok && initRes.ProtocolVersion >= batchDisallowedVersion {
					gate.batchDisallowed.Store(true)
				}
			}
			return res, err
		}
	}
}

func strictToolArgsMiddleware() sdkmcp.Middleware {
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
			if method != "tools/call" {
				return next(ctx, method, req)
			}
			callReq, ok := req.(*sdkmcp.CallToolRequest)
			if !ok || callReq.Params == nil || len(callReq.Params.Arguments) == 0 {
				return next(ctx, method, req)
			}
			if !jsontext.Value(callReq.Params.Arguments).IsValid() {
				op := toolOperationName(callReq.Params.Name)
				res, _, resErr := usageResult(op, errors.New("invalid or duplicate JSON argument keys"))
				if resErr != nil {
					return nil, resErr
				}
				return res, nil
			}
			return next(ctx, method, req)
		}
	}
}

func toolOperationName(tool string) string {
	switch tool {
	case "mesh_hosts":
		return "hosts.list"
	case "mesh_sessions":
		return "sessions.list"
	case "mesh_run":
		return RunOperation
	case "mesh_jobs":
		return "jobs.list"
	default:
		return "tools.call"
	}
}

// startStdinPump forwards stdin into an io.Pipe for sdkmcp.IOTransport so stdin
// EOF is always observed even if the SDK decoder already exited on a framing
// error while stdout is backpressured.
func startStdinPump(
	stdin io.ReadCloser,
	eofSeen *atomic.Bool,
	fatalFrameSeen *atomic.Bool,
	batchDisallowed *atomic.Bool,
	onCancel func(),
	onFatalFrame func(),
	maxLineLength int,
) (io.ReadCloser, func()) {
	pipeR, pipeW := io.Pipe()
	go pumpStdinLoop(stdin, pipeW, eofSeen, fatalFrameSeen, batchDisallowed, onCancel, onFatalFrame, maxLineLength)
	stop := func() {
		_ = pipeR.Close()
		_ = pipeW.Close()
		if file, ok := stdin.(*os.File); ok {
			_ = file.SetReadDeadline(time.Now())
		}
	}
	return pipeR, stop
}

func pumpStdinLoop(
	stdin io.Reader,
	pipeW *io.PipeWriter,
	eofSeen *atomic.Bool,
	fatalFrameSeen *atomic.Bool,
	batchDisallowed *atomic.Bool,
	onCancel func(),
	onFatalFrame func(),
	maxLineLength int,
) {
	var lineBuf []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := stdin.Read(buf)
		if n > 0 {
			var fatalFrame bool
			lineBuf, fatalFrame = inspectInboundChunk(lineBuf, buf[:n], maxLineLength, batchDisallowed)
			if _, wErr := pipeW.Write(buf[:n]); wErr != nil {
				return
			}
			if fatalFrame {
				fatalFrameSeen.Store(true)
				onFatalFrame()
			}
		}
		if err != nil {
			finishStdinPump(pipeW, eofSeen, onCancel, err)
			return
		}
	}
}

func finishStdinPump(pipeW *io.PipeWriter, eofSeen *atomic.Bool, onCancel func(), err error) {
	if errors.Is(err, io.EOF) {
		eofSeen.Store(true)
		_ = pipeW.Close()
	} else {
		_ = pipeW.CloseWithError(err)
	}
	onCancel()
}

func inspectInboundChunk(lineBuf, chunk []byte, maxLineLength int, batchDisallowed *atomic.Bool) ([]byte, bool) {
	fatal := false
	for len(chunk) > 0 {
		idx := bytes.IndexByte(chunk, '\n')
		if idx < 0 {
			if maxLineLength > 0 && len(lineBuf)+len(chunk) > maxLineLength {
				return lineBuf[:0], true
			}
			return append(lineBuf, chunk...), fatal
		}
		line := chunk[:idx]
		if len(lineBuf) > 0 {
			if maxLineLength > 0 && len(lineBuf)+len(line) > maxLineLength {
				return lineBuf[:0], true
			}
			lineBuf = append(lineBuf, line...)
			line = lineBuf
		}
		if isFatalSDKFrame(line, maxLineLength, batchDisallowed) {
			fatal = true
		}
		lineBuf = lineBuf[:0]
		chunk = chunk[idx+1:]
	}
	return lineBuf, fatal
}

func isFatalSDKFrame(line []byte, maxLineLength int, batchDisallowed *atomic.Bool) bool {
	if maxLineLength > 0 && len(line) > maxLineLength {
		return true
	}
	noCR := bytes.TrimSuffix(line, []byte{'\r'})
	trimmed := bytes.TrimSpace(noCR)
	if len(trimmed) == 0 {
		return false
	}
	// Match go-sdk's ioConn framing and JSON-RPC decode checks: any trailing
	// separator other than \r/\n, invalid JSON, disallowed batch, or invalid
	// JSON-RPC message causes the SDK reader to exit fatally.
	if len(noCR) > 0 && noCR[len(noCR)-1] != trimmed[len(trimmed)-1] {
		return true
	}
	if !jsontext.Value(trimmed).IsValid(jsontext.AllowDuplicateNames(true)) {
		return true
	}
	if trimmed[0] == '[' {
		return isFatalBatchFrame(trimmed, batchDisallowed)
	}
	_, err := jsonrpc.DecodeMessage(trimmed)
	return err != nil
}

func isFatalBatchFrame(trimmed []byte, batchDisallowed *atomic.Bool) bool {
	if batchDisallowed != nil && batchDisallowed.Load() {
		return true
	}
	var rawBatch []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawBatch); err != nil || len(rawBatch) == 0 {
		return true
	}
	for _, raw := range rawBatch {
		if _, err := jsonrpc.DecodeMessage(raw); err != nil {
			return true
		}
	}
	return false
}

type writeResult struct {
	n   int
	err error
}

// cancelableWriter runs stdout writes on one dedicated goroutine with explicit
// owned copies so shutdown (stdin EOF, SIGTERM, or fatal framing errors) can
// immediately unblock a backpressured pipe without mutating borrowed slices.
type cancelableWriter struct {
	shutdown       context.Context
	cancelShutdown func()
	dst            io.Writer

	reqs      chan []byte
	replies   chan writeResult
	stop      chan struct{}
	closeOnce sync.Once

	errMu    sync.Mutex
	writeErr error
}

func newCancelableWriter(shutdown context.Context, dst io.Writer, cancelShutdown func()) *cancelableWriter {
	w := &cancelableWriter{
		shutdown:       shutdown,
		cancelShutdown: cancelShutdown,
		dst:            dst,
		reqs:           make(chan []byte),
		replies:        make(chan writeResult, 1),
		stop:           make(chan struct{}),
	}
	go w.loop()
	return w
}

func (w *cancelableWriter) loop() {
	for {
		select {
		case data := <-w.reqs:
			n, err := w.dst.Write(data)
			w.replies <- writeResult{n: n, err: err}
		case <-w.stop:
			return
		}
	}
}

func (w *cancelableWriter) Write(p []byte) (int, error) {
	if err := w.shutdown.Err(); err != nil {
		return 0, fmt.Errorf("write stdio: %w", err)
	}
	buf := bytes.Clone(p)
	select {
	case w.reqs <- buf:
	case <-w.shutdown.Done():
		return 0, fmt.Errorf("write stdio: %w", w.shutdown.Err())
	}
	select {
	case res := <-w.replies:
		if res.err != nil {
			w.recordWriteError(res.err)
			w.cancelShutdown()
		}
		return res.n, res.err
	case <-w.shutdown.Done():
		return 0, fmt.Errorf("write stdio: %w", w.shutdown.Err())
	}
}

func (w *cancelableWriter) recordWriteError(err error) {
	if w.shutdown.Err() != nil {
		return
	}
	w.errMu.Lock()
	if w.writeErr == nil {
		w.writeErr = err
	}
	w.errMu.Unlock()
}

func (w *cancelableWriter) writeError() error {
	w.errMu.Lock()
	defer w.errMu.Unlock()
	return w.writeErr
}

func (w *cancelableWriter) Close() error {
	w.closeOnce.Do(func() {
		close(w.stop)
		if file, ok := w.dst.(*os.File); ok {
			_ = file.SetWriteDeadline(time.Now())
			return
		}
		if closer, ok := w.dst.(io.Closer); ok {
			_ = closer.Close()
		}
	})
	return nil
}
