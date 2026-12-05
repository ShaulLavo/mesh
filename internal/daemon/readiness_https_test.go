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
		if !respondsOnHTTPS(t.Context(), server.Listener.Addr().String(), httpsTestAuthority, false) {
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
		if respondsOnHTTPS(ctx, server.Listener.Addr().String(), httpsTestAuthority, false) {
			t.Fatal("a TLS listener that never answered HTTP passed readiness")
		}
	})
}

func TestProxiedHTTPSReadinessUsesRealSocketAndPreservesForwarderTrust(t *testing.T) {
	t.Run("authorized forwarder", func(t *testing.T) {
		testProxiedHTTPSReadiness(t, []uint32{proxyTestUID(t)}, true)
	})
	t.Run("no authorized forwarders", func(t *testing.T) {
		testProxiedHTTPSReadiness(t, nil, false)
	})
}

func testProxiedHTTPSReadiness(t *testing.T, forwarders []uint32, ready bool) {
	t.Helper()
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
		proxyForwarderUIDs: forwarders,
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
	if got := r.probes[0](probe); got != ready {
		t.Fatalf("proxied HTTPS readiness = %v, want %v", got, ready)
	}
	unforwarded, stopUnforwarded := context.WithTimeout(ctx, listenerProbeBudget)
	defer stopUnforwarded()
	if respondsOnHTTPS(unforwarded, listener.Addr().String(), httpsTestAuthority, false) {
		t.Fatal("a network connection bypassed PROXY forwarder authentication")
	}
}

func TestProxiedHTTPSReadinessRejectsAnUnservicedSocket(t *testing.T) {
	idle, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close() //nolint:errcheck // test-owned socket
	stalled, stopStalled := context.WithTimeout(t.Context(), listenerProbeBudget)
	defer stopStalled()
	if respondsOnHTTPS(stalled, idle.Addr().String(), httpsTestAuthority, true) {
		t.Fatal("a bound PROXY listener that never accepted passed readiness")
	}
}
