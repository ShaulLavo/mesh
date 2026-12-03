package transport

import (
	"context"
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
	closed   bool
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
		handler(w, r)
	}))
	server.Config.ConnState = server.trackHijack
	t.Cleanup(func() {
		server.Close()
		server.closeHijacked()
		server.waitHandlers(t)
	})
	return server
}

// trackHijack remembers each connection a WebSocket hijacks, which httptest
// stops tracking, so cleanup can close it and unblock its handler. A
// connection hijacked after that close is closed as it arrives.
func (s *handlerServer) trackHijack(conn net.Conn, state http.ConnState) {
	if state != http.StateHijacked {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = conn.Close()
		return
	}
	s.hijacked = append(s.hijacked, conn)
}

// closeHijacked closes every hijacked connection, now and later. Handlers
// blocked reading a peer that stays connected then fail their read and
// return.
func (s *handlerServer) closeHijacked() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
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
	parent := t
	ok := t.Run("server", func(t *testing.T) {
		reading := make(chan struct{})
		server := newHandlerServer(t, func(w http.ResponseWriter, r *http.Request) {
			defer close(returned)
			_ = Serve(w, r, readOneFrame(reading))
		})
		conn, err := Dial(t.Context(), server.URL, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// The client outlives the subtest, so the parent closes it even when
		// the subtest's cleanup fails.
		parent.Cleanup(func() { _ = conn.Close() })
		<-reading
	})
	if !ok {
		t.FailNow()
	}
	select {
	case <-returned:
	default:
		t.Fatal("handler still running after its server's cleanup")
	}
}

// readOneFrame signals reading, then blocks on one frame from its peer.
func readOneFrame(reading chan<- struct{}) Handler {
	return func(_ context.Context, conn Conn) error {
		close(reading)
		if _, err := conn.ReadFrame(); err != nil {
			return fmt.Errorf("read frame: %w", err)
		}
		return nil
	}
}
