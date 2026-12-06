package mcp

import (
	"context"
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

var (
	activeShutdownGates sync.Map // map[*sdkmcp.Server]*shutdownGate
	errBatchDisallowed  = errors.New("JSON-RPC batching is not supported in 2025-06-18 and later")
)

// ServeStdio runs server over stdio using the pinned SDK's IOTransport, canceling
// in-flight handler contexts on context cancellation (SIGINT/SIGTERM) or stdin EOF,
// and unblocking backpressured stdout writes whenever the SDK reader reports any
// fatal read/framing error.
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

	var cleanEOF atomic.Bool
	reader := &batchGuardReader{
		inner:           stdin,
		batchDisallowed: &gate.batchDisallowed,
		cleanEOF:        &cleanEOF,
		claimCause:      gate.claimCause,
		onReadStop:      cancelWriter,
	}
	writer := newCancelableWriter(writerCtx, stdout, gate.claimCause, triggerShutdown)
	transport := &stdioShutdownTransport{
		inner:        &sdkmcp.IOTransport{Reader: reader, Writer: writer},
		cleanEOF:     &cleanEOF,
		onEOF:        triggerShutdown,
		onFatalRead:  cancelWriter,
		onConnClosed: triggerShutdown,
	}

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
		return selectStdioError(waitErr, gate.shutdownCause(), cleanEOF.Load())
	}
}

func selectStdioError(waitErr, cause error, cleanEOF bool) error {
	// A genuine stdout failure claimed before shutdown stays the cause even if a
	// later batch or cancellation closes the session.
	if cause != nil && !errors.Is(cause, errBatchDisallowed) {
		return fmt.Errorf("mcp: serve stdio: %w", cause)
	}
	// The guard cancels stdout as it rejects a batch, so a reply already in
	// flight can fail and close the transport before the SDK sees the read
	// error. Only that cancellation is replaced; other errors stand.
	if errors.Is(cause, errBatchDisallowed) && errors.Is(waitErr, context.Canceled) {
		return fmt.Errorf("mcp: serve stdio: %w", errBatchDisallowed)
	}
	if waitErr == nil {
		return nil
	}
	if cleanEOF && errors.Is(waitErr, context.Canceled) {
		return nil
	}
	return fmt.Errorf("mcp: serve stdio: %w", waitErr)
}

type shutdownGate struct {
	mu              sync.Mutex
	closed          bool
	nextID          uint64
	cancels         map[uint64]context.CancelFunc
	batchDisallowed atomic.Bool
	// cause records the first fatal stdio cause (errBatchDisallowed or a
	// genuine stdout write failure).
	cause error
}

func newShutdownGate() *shutdownGate {
	return &shutdownGate{cancels: make(map[uint64]context.CancelFunc)}
}

func (g *shutdownGate) claimCause(err error) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.cause != nil {
		return false
	}
	g.cause = err
	return true
}

func (g *shutdownGate) shutdownCause() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cause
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

// batchGuardReader enforces MCP's post-2025-06-18 ban on JSON-RPC array batches
// at the byte stream boundary and observes raw stdin EOF/read stops so backpressured
// stdout writes unblock as soon as reading ends.
type batchGuardReader struct {
	inner           io.ReadCloser
	batchDisallowed *atomic.Bool
	cleanEOF        *atomic.Bool
	claimCause      func(error) bool
	onReadStop      func()

	depth      int
	inString   bool
	escaped    bool
	dirty      bool
	pendingEOF bool
}

func (r *batchGuardReader) Read(p []byte) (int, error) {
	if r.pendingEOF {
		r.pendingEOF = false
		return r.finishEOF()
	}
	n, err := r.inner.Read(p)
	if n > 0 && r.hasDisallowedBatch(p[:n]) {
		r.claimCause(errBatchDisallowed)
		r.onReadStop()
		return 0, errBatchDisallowed
	}
	if err == nil {
		return n, nil
	}
	if errors.Is(err, io.EOF) {
		if n > 0 {
			r.pendingEOF = true
			return n, nil
		}
		return r.finishEOF()
	}
	r.onReadStop()
	return n, fmt.Errorf("read stdio: %w", err)
}

func (r *batchGuardReader) finishEOF() (int, error) {
	if r.depth == 0 && !r.inString && !r.dirty {
		r.cleanEOF.Store(true)
	}
	r.onReadStop()
	return 0, io.EOF
}

func (r *batchGuardReader) hasDisallowedBatch(chunk []byte) bool {
	for _, b := range chunk {
		if r.consumeByte(b) {
			return true
		}
	}
	return false
}

func (r *batchGuardReader) consumeByte(b byte) bool {
	if r.inString {
		r.consumeStringByte(b)
		return false
	}
	if r.depth == 0 {
		return r.consumeTopLevelByte(b)
	}
	switch b {
	case '"':
		r.inString = true
	case '{', '[':
		r.depth++
	case '}', ']':
		r.depth--
	}
	return false
}

func (r *batchGuardReader) consumeStringByte(b byte) {
	if r.escaped {
		r.escaped = false
		return
	}
	if b == '\\' {
		r.escaped = true
		return
	}
	if b == '"' {
		r.inString = false
	}
}

func (r *batchGuardReader) consumeTopLevelByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r':
		return false
	case '[':
		if r.batchDisallowed.Load() {
			return true
		}
		r.depth = 1
		return false
	case '{':
		r.depth = 1
		return false
	default:
		r.dirty = true
		return false
	}
}

func (r *batchGuardReader) Close() error {
	if err := r.inner.Close(); err != nil {
		return fmt.Errorf("close stdio reader: %w", err)
	}
	return nil
}

type stdioShutdownTransport struct {
	inner        sdkmcp.Transport
	cleanEOF     *atomic.Bool
	onEOF        func()
	onFatalRead  func()
	onConnClosed func()
}

func (t *stdioShutdownTransport) Connect(ctx context.Context) (sdkmcp.Connection, error) {
	conn, err := t.inner.Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect stdio transport: %w", err)
	}
	return &stdioShutdownConn{
		Connection:   conn,
		cleanEOF:     t.cleanEOF,
		onEOF:        t.onEOF,
		onFatalRead:  t.onFatalRead,
		onConnClosed: t.onConnClosed,
	}, nil
}

type stdioShutdownConn struct {
	sdkmcp.Connection
	cleanEOF     *atomic.Bool
	onEOF        func()
	onFatalRead  func()
	onConnClosed func()
}

func (c *stdioShutdownConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if err == nil {
		return msg, nil
	}
	if errors.Is(err, io.EOF) {
		if c.cleanEOF.Load() {
			c.onEOF()
			return nil, io.EOF
		}
		c.onFatalRead()
		return nil, io.EOF
	}
	c.onFatalRead()
	return nil, fmt.Errorf("read stdio message: %w", err)
}

func (c *stdioShutdownConn) Close() error {
	c.onConnClosed()
	if err := c.Connection.Close(); err != nil {
		return fmt.Errorf("close stdio connection: %w", err)
	}
	return nil
}

type writeResult struct {
	n   int
	err error
}

// cancelableWriter runs stdout writes on one dedicated goroutine with explicit
// owned copies so shutdown (stdin EOF, SIGTERM, or fatal SDK read errors) can
// immediately unblock a backpressured pipe without mutating borrowed slices.
type cancelableWriter struct {
	shutdown       context.Context
	claimCause     func(error) bool
	cancelShutdown func()
	dst            io.Writer

	reqs      chan []byte
	replies   chan writeResult
	stop      chan struct{}
	closeOnce sync.Once
}

func newCancelableWriter(shutdown context.Context, dst io.Writer, claimCause func(error) bool, cancelShutdown func()) *cancelableWriter {
	w := &cancelableWriter{
		shutdown:       shutdown,
		claimCause:     claimCause,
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
	buf := make([]byte, len(p))
	copy(buf, p)
	select {
	case w.reqs <- buf:
	case <-w.shutdown.Done():
		return 0, fmt.Errorf("write stdio: %w", w.shutdown.Err())
	}
	select {
	case res := <-w.replies:
		if res.err != nil {
			if err := w.shutdown.Err(); err != nil {
				return 0, fmt.Errorf("write stdio: %w", err)
			}
			// A write error that loses to an already-claimed cause (such as a
			// rejected batch before onReadStop cancels writerCtx) takes the
			// canceled-write path so it cannot surface through the SDK as a new
			// failure.
			if !w.claimCause(res.err) {
				return 0, fmt.Errorf("write stdio: %w", context.Canceled)
			}
			w.cancelShutdown()
		}
		return res.n, res.err
	case <-w.shutdown.Done():
		return 0, fmt.Errorf("write stdio: %w", w.shutdown.Err())
	}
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
