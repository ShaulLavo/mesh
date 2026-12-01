package mcp

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

var activeShutdownGates sync.Map // map[*sdkmcp.Server]*shutdownGate

// ServeStdio runs server over stdio using the pinned SDK's IOTransport directly
// (preserving the concrete SDK connection and negotiated protocol version rules),
// while canceling in-flight handler contexts and unblocking backpressured stdout
// writes on context cancellation (SIGINT/SIGTERM) or stdin EOF.
func ServeStdio(ctx context.Context, server *sdkmcp.Server, stdin io.ReadCloser, stdout io.Writer) error {
	shutdownCtx, cancelShutdown := context.WithCancel(ctx)
	gate := newShutdownGate()
	triggerShutdown := func() {
		gate.close()
		cancelShutdown()
	}
	defer triggerShutdown()

	activeShutdownGates.Store(server, gate)
	defer activeShutdownGates.Delete(server)

	var eofSeen atomic.Bool
	reader := &eofCancelReader{
		inner:    stdin,
		eofSeen:  &eofSeen,
		onCancel: triggerShutdown,
	}
	writer := newCancelableWriter(shutdownCtx, stdout, triggerShutdown)
	transport := &sdkmcp.IOTransport{Reader: reader, Writer: writer}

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
		if eofSeen.Load() && waitErr == nil {
			return nil
		}
		if waitErr != nil {
			if eofSeen.Load() && errors.Is(waitErr, context.Canceled) {
				return nil
			}
			return fmt.Errorf("mcp: serve stdio: %w", waitErr)
		}
		return nil
	}
}

type shutdownGate struct {
	mu      sync.Mutex
	closed  bool
	nextID  uint64
	cancels map[uint64]context.CancelFunc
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
			return next(callCtx, method, req)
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

type eofCancelReader struct {
	inner    io.ReadCloser
	eofSeen  *atomic.Bool
	onCancel func()
}

func (r *eofCancelReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if err == nil {
		return n, nil
	}
	if errors.Is(err, io.EOF) {
		if n > 0 {
			return n, nil
		}
		r.eofSeen.Store(true)
		r.onCancel()
		return 0, io.EOF
	}
	r.onCancel()
	return n, fmt.Errorf("read stdio: %w", err)
}

func (r *eofCancelReader) Close() error {
	r.onCancel()
	if err := r.inner.Close(); err != nil {
		return fmt.Errorf("close stdio reader: %w", err)
	}
	return nil
}

type writeResult struct {
	n   int
	err error
}

// cancelableWriter runs stdout writes on one dedicated goroutine with explicit
// owned copies so shutdown (stdin EOF or SIGTERM) can immediately unblock a
// backpressured pipe without hanging the server or mutating borrowed slices.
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
