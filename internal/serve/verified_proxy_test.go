package serve

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shaul/mesh/internal/sockdiag"
)

// memoryListener connects a proxy to its program inside one synctest bubble,
// so an hour of waiting takes no real time.
type memoryListener struct {
	connections chan net.Conn
	closed      chan struct{}
}

func (l *memoryListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memoryListener) Close() error {
	close(l.closed)
	return nil
}

func (l *memoryListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *memoryListener) dial(context.Context, string, string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// startManagedProxy serves program behind the proxy of a route with a command.
func startManagedProxy(t *testing.T, program http.HandlerFunc) (http.Handler, *http.Server) {
	t.Helper()
	listener := &memoryListener{connections: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: program, ReadHeaderTimeout: time.Second}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = server.Serve(listener)
	}()
	attributed := sockdiag.AttributedListener{Address: netip.MustParseAddrPort("127.0.0.1:5173"), Own: true, Identity: 1}
	pool := newAttributedTransportPool()
	transport := pool.forListener(attributed)
	transport.DialContext = listener.dial
	t.Cleanup(func() {
		_ = server.Close()
		<-served
		transport.CloseIdleConnections()
	})
	resolve := func(context.Context, string, uint16) (sockdiag.AttributedListener, bool, error) {
		return attributed, true, nil
	}
	return verifiedProxyHandler("dev", 5173, "/", false, resolve, pool), server
}

func TestManagedRouteWaitsForASlowAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proxy, _ := startManagedProxy(t, func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(time.Hour)
			_, _ = io.WriteString(w, "finished report")
		})
		response := httptest.NewRecorder()
		proxy.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://mesh.invalid/report", nil))
		if response.Code != http.StatusOK || response.Body.String() != "finished report" {
			t.Fatalf("slow answer = %d %q", response.Code, response.Body.String())
		}
	})
}

func TestManagedRouteRequestEndsWithItsClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ended := make(chan struct{})
		proxy, _ := startManagedProxy(t, func(_ http.ResponseWriter, request *http.Request) {
			<-request.Context().Done()
			close(ended)
		})
		ctx, leave := context.WithTimeout(t.Context(), time.Hour)
		defer leave()
		proxy.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "http://mesh.invalid/report", nil))
		<-ended
	})
}

func TestManagedRouteRequestEndsWithItsProgram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proxy, program := startManagedProxy(t, func(_ http.ResponseWriter, request *http.Request) {
			<-request.Context().Done()
		})
		time.AfterFunc(time.Hour, func() { _ = program.Close() })
		response := httptest.NewRecorder()
		proxy.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://mesh.invalid/report", nil))
		if response.Code != http.StatusBadGateway {
			t.Fatalf("answer after the program ended = %d, want 502", response.Code)
		}
	})
}
