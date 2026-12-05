package daemon

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

const httpsTestAuthority = "example.com"

func TestHTTPSReadinessRequiresAnActualBoundReply(t *testing.T) {
	t.Run("direct HTTPS reply", func(t *testing.T) {
		server := httptest.NewTLSServer(serviceOnlyHTTPSHandler(listenerConfig{}))
		defer server.Close()
		if !respondsOnHTTPS(t.Context(), httpsTestAuthority, testHTTPSDial(server.Listener.Addr())) {
			t.Fatal("the actual HTTPS refusal did not satisfy readiness")
		}
	})
	t.Run("TLS without an HTTP reply", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			<-req.Context().Done()
		}))
		defer server.Close()
		ctx, cancel := context.WithTimeout(t.Context(), listenerProbeBudget)
		defer cancel()
		if respondsOnHTTPS(ctx, httpsTestAuthority, testHTTPSDial(server.Listener.Addr())) {
			t.Fatal("a TLS listener that never answered HTTP passed readiness")
		}
	})
}

func TestProxiedHTTPSReadinessUsesRealSocketAndPreservesForwarderTrust(t *testing.T) {
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &daemonReadiness{ctx: ctx, expected: 1}
	var group sync.WaitGroup
	fatal := make(chan error, 1)
	server := startPrivateHTTPS(ctx, listenerConfig{
		httpsProxyProtocol: true,
		httpsProbeName:     httpsTestAuthority,
		tlsConfig:          cert.TLS.Clone(),
		readiness:          r,
	}, listener, &group, fatal)
	defer func() {
		cancel()
		_ = server.Close()
		group.Wait()
	}()
	probe, stopProbe := context.WithTimeout(ctx, listenerProbeBudget)
	defer stopProbe()
	if !r.probes[0](probe) {
		t.Fatal("the proxied HTTPS server did not prove its socket and its TLS reply")
	}
	if respondsOnHTTPS(probe, httpsTestAuthority, testHTTPSDial(listener.Addr())) {
		t.Fatal("a network connection bypassed PROXY forwarder authentication")
	}

	idle, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close() //nolint:errcheck // test-owned socket
	stalled, stopStalled := context.WithTimeout(ctx, listenerProbeBudget)
	defer stopStalled()
	if rejectsInvalidForward(stalled, testHTTPSDial(idle.Addr())) {
		t.Fatal("a bound PROXY listener that never accepted passed readiness")
	}
}

func testHTTPSDial(addr net.Addr) httpsProbeDial {
	return func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr.String())
	}
}
