package transport

import (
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
}

// newHandlerServer starts a tracked server. Its cleanup closes the server and
// waits for every handler, so a test must register any log capture first and
// close its client connections before cleanup.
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
	t.Cleanup(func() {
		server.Close()
		server.waitHandlers(t)
	})
	return server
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

// sendServeResult hands a handler's result to its test, or drops it once the
// test has ended, so an unexpected extra connection cannot block a handler on
// a full channel while cleanup waits for it.
func sendServeResult(t testing.TB, results chan<- error, err error) {
	select {
	case results <- err:
	case <-t.Context().Done():
	}
}
