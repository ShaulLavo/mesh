package transport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// handlerServer is an httptest server that knows when its handlers return.
// httptest's Close stops tracking a request once its WebSocket hijacks the
// connection, so a transport handler can still be logging its stream failure
// after Close. Those lines would land in a later test's log capture.
type handlerServer struct {
	*httptest.Server
	handlers sync.WaitGroup
	mu       sync.Mutex
	hijacked []net.Conn
}

// newHandlerServer starts a tracked server. Its cleanup closes the server and
// every hijacked connection, then waits for every handler, so a test must
// register any log capture first.
func newHandlerServer(t testing.TB, handler http.HandlerFunc) *handlerServer {
	t.Helper()
	server := newUnstartedHandlerServer(t, handler)
	server.Start()
	return server
}

func newUnstartedHandlerServer(t testing.TB, handler http.HandlerFunc) *handlerServer {
	t.Helper()
	server := &handlerServer{}
	server.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.handlers.Add(1)
		defer server.handlers.Done()
		handler(hijackRecorder{ResponseWriter: w, server: server}, r)
	}))
	t.Cleanup(func() {
		server.Close()
		server.closeHijacked()
		server.waitHandlers(t)
	})
	return server
}

// hijackRecorder remembers each connection a handler hijacks, so cleanup can
// close the sockets httptest no longer tracks and unblock their handlers.
type hijackRecorder struct {
	http.ResponseWriter
	server *handlerServer
}

func (w hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer cannot hijack")
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // the test writer passes the server's answer through
	}
	w.server.mu.Lock()
	w.server.hijacked = append(w.server.hijacked, conn)
	w.server.mu.Unlock()
	return conn, rw, nil
}

// closeHijacked closes every hijacked connection. Handlers blocked reading a
// peer that stays connected then fail their read and return.
func (s *handlerServer) closeHijacked() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.hijacked {
		_ = conn.Close()
	}
}

// waitHandlers waits until every request handler has returned.
func (s *handlerServer) waitHandlers(t testing.TB) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		s.handlers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("server handlers did not return")
	}
}

// sendUntil hands a tracked handler's value to its test, or drops it once
// done closes, so an unexpected extra connection cannot block a handler on a
// full channel while cleanup waits for it. Tests pass t.Context().Done(),
// which closes just before cleanups run.
func sendUntil[T any](done <-chan struct{}, ch chan<- T, value T) {
	select {
	case ch <- value:
	case <-done:
	}
}

// A peer that stays connected without sending must not hold a handler
// blocked in ReadFrame past its server's cleanup.
func TestHandlerServerCleanupReleasesConnectedPeer(t *testing.T) {
	returned := make(chan struct{})
	var client Conn
	t.Run("server", func(t *testing.T) {
		reading := make(chan struct{})
		server := newHandlerServer(t, func(w http.ResponseWriter, r *http.Request) {
			defer close(returned)
			_ = Serve(w, r, func(_ context.Context, conn Conn) error {
				close(reading)
				if _, err := conn.ReadFrame(); err != nil {
					return fmt.Errorf("read frame: %w", err)
				}
				return nil
			})
		})
		conn, err := Dial(t.Context(), server.URL, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		client = conn
		<-reading
	})
	defer func() { _ = client.Close() }()
	select {
	case <-returned:
	default:
		t.Fatal("handler still running after its server's cleanup")
	}
}
