package mcp

import (
	"bytes"
	"context"
	"encoding/json"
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

const maxJSONNestingDepth = 64

var activeShutdownChannels sync.Map // map[*sdkmcp.Server]<-chan struct{}

// ServeStdio runs server over stdio using the pinned SDK's newline-delimited JSON
// framing, canceling in-flight handler contexts and unblocking backpressured stdout
// writes on context cancellation (SIGINT/SIGTERM) or stdin EOF.
func ServeStdio(ctx context.Context, server *sdkmcp.Server, stdin io.ReadCloser, stdout io.Writer) error {
	shutdownCtx, cancelShutdown := context.WithCancel(ctx)
	defer cancelShutdown()

	activeShutdownChannels.Store(server, shutdownCtx.Done())
	defer activeShutdownChannels.Delete(server)

	writer := newCancelableWriter(shutdownCtx, stdout, cancelShutdown)
	var eofSeen atomic.Bool
	transport := &stdioShutdownTransport{
		inner:          &sdkmcp.IOTransport{Reader: stdin, Writer: writer},
		cancelShutdown: cancelShutdown,
		eofSeen:        &eofSeen,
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
		cancelShutdown()
		_ = session.Close()
		<-ssClosed
		return fmt.Errorf("mcp: serve stdio: %w", ctx.Err())
	case waitErr := <-ssClosed:
		cancelShutdown()
		_ = writer.Close()
		if writeErr := writer.writeError(); writeErr != nil {
			return fmt.Errorf("mcp: serve stdio: %w", writeErr)
		}
		if eofSeen.Load() {
			return nil
		}
		if waitErr != nil {
			return fmt.Errorf("mcp: serve stdio: %w", waitErr)
		}
		return nil
	}
}

func shutdownContextMiddleware(server *sdkmcp.Server) sdkmcp.Middleware {
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
			raw, ok := activeShutdownChannels.Load(server)
			if !ok {
				return next(ctx, method, req)
			}
			shutdownDone := raw.(<-chan struct{})
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				select {
				case <-shutdownDone:
					cancel()
				case <-callCtx.Done():
				}
			}()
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
			if err := validateNoDuplicateJSONKeys(callReq.Params.Arguments); err != nil {
				op := toolOperationName(callReq.Params.Name)
				res, env, resErr := usageResult(op, err)
				if resErr != nil {
					return nil, resErr
				}
				res.StructuredContent = env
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

func validateNoDuplicateJSONKeys(raw json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := validateJSONValue(dec, 0); err != nil {
		return err
	}
	if tok, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("unexpected trailing JSON token %v", tok)
	}
	return nil
}

func validateJSONValue(dec *json.Decoder, depth int) error {
	if depth > maxJSONNestingDepth {
		return fmt.Errorf("arguments exceed maximum JSON nesting depth")
	}
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("invalid JSON arguments: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if delim == '{' {
		return validateJSONObject(dec, depth+1)
	}
	if delim == '[' {
		return validateJSONArray(dec, depth+1)
	}
	return fmt.Errorf("unexpected JSON delimiter %q", delim)
}

func validateJSONObject(dec *json.Decoder, depth int) error {
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("invalid JSON object key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return fmt.Errorf("JSON object key must be a string")
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("duplicate JSON argument key %q", key)
		}
		seen[key] = struct{}{}
		if err := validateJSONValue(dec, depth); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return fmt.Errorf("unterminated JSON object")
	}
	return nil
}

func validateJSONArray(dec *json.Decoder, depth int) error {
	for dec.More() {
		if err := validateJSONValue(dec, depth); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim(']') {
		return fmt.Errorf("unterminated JSON array")
	}
	return nil
}

type stdioShutdownTransport struct {
	inner          sdkmcp.Transport
	cancelShutdown context.CancelFunc
	eofSeen        *atomic.Bool
}

func (t *stdioShutdownTransport) Connect(ctx context.Context) (sdkmcp.Connection, error) {
	conn, err := t.inner.Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect stdio transport: %w", err)
	}
	return &stdioShutdownConn{
		Connection:     conn,
		cancelShutdown: t.cancelShutdown,
		eofSeen:        t.eofSeen,
	}, nil
}

type stdioShutdownConn struct {
	sdkmcp.Connection
	cancelShutdown context.CancelFunc
	eofSeen        *atomic.Bool
}

func (c *stdioShutdownConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if err != nil {
		c.cancelShutdown()
		if errors.Is(err, io.EOF) {
			c.eofSeen.Store(true)
			return nil, io.EOF
		}
		return nil, fmt.Errorf("read stdio message: %w", err)
	}
	return msg, nil
}

func (c *stdioShutdownConn) Close() error {
	c.cancelShutdown()
	if err := c.Connection.Close(); err != nil {
		return fmt.Errorf("close stdio connection: %w", err)
	}
	return nil
}

type writeResult struct {
	n   int
	err error
}

// cancelableWriter runs stdout writes on one dedicated goroutine so shutdown
// (stdin EOF or SIGTERM) can immediately unblock a backpressured pipe without
// hanging the MCP server or allocating a goroutine per frame.
type cancelableWriter struct {
	shutdown       context.Context
	cancelShutdown context.CancelFunc
	dst            io.Writer

	reqs      chan []byte
	replies   chan writeResult
	stop      chan struct{}
	closeOnce sync.Once

	errMu    sync.Mutex
	writeErr error
}

func newCancelableWriter(shutdown context.Context, dst io.Writer, cancelShutdown context.CancelFunc) *cancelableWriter {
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
	select {
	case w.reqs <- p:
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
