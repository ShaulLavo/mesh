package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// reusedConnection sends every request over one HTTP/2 connection opened for
// sni, as a browser does when the certificate also covers the requested host.
type reusedConnection struct {
	sni    string
	client *http.Client
	state  tls.ConnectionState
}

type reusedResponse struct {
	status int
	body   string
}

func (p *privateIngress) connect(t *testing.T, peer, sni string, rootPEM []byte, sessions tls.ClientSessionCache) *reusedConnection {
	t.Helper()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(rootPEM) {
		t.Fatal("append root cert")
	}
	raw, err := net.DialTimeout("tcp4", p.addr, runtimeTestTimeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := raw.SetDeadline(time.Now().Add(runtimeTestTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(raw, "PROXY TCP4 "+peer+" 127.0.0.1 40000 443\r\n"); err != nil {
		t.Fatal(err)
	}
	secured := tls.Client(raw, &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: sni, NextProtos: []string{"h2"}, ClientSessionCache: sessions,
	})
	if err := secured.Handshake(); err != nil {
		t.Fatalf("TLS handshake for %s: %v", sni, err)
	}
	// One buffered connection: a second dial would block until the request times out.
	conns := make(chan net.Conn, 1)
	conns <- secured
	transport := &http.Transport{
		ForceAttemptHTTP2: true,
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			select {
			case conn := <-conns:
				return conn, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &reusedConnection{
		sni:    sni,
		client: &http.Client{Transport: transport, Timeout: runtimeTestTimeout},
		state:  secured.ConnectionState(),
	}
}

func (c *reusedConnection) get(t *testing.T, host string, headers map[string]string) reusedResponse {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+c.sni+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := c.client.Do(request)
	if err != nil {
		t.Fatalf("GET %s over the %s connection: %v", host, c.sni, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.ProtoMajor != 2 {
		t.Fatalf("GET %s used %s, want HTTP/2", host, response.Proto)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return reusedResponse{status: response.StatusCode, body: string(body)}
}

func (c *reusedConnection) want(t *testing.T, host, body string) {
	t.Helper()
	if got := c.get(t, host, nil); got.status != http.StatusOK || got.body != body {
		t.Fatalf("%s over the %s connection = %+v, want 200 %q", host, c.sni, got, body)
	}
}

func (c *reusedConnection) wantMisdirected(t *testing.T, host string) {
	t.Helper()
	if got := c.get(t, host, nil); got.status != http.StatusMisdirectedRequest {
		t.Fatalf("%s over the %s connection = %+v, want 421", host, c.sni, got)
	}
}

func TestReusedConnectionServesTheRequestedPrivateHost(t *testing.T) {
	ingress := newPrivateIngress(t)
	root := ingress.rotate(t, 101, ingress.wildcard, ingress.exactServiceHost)
	bodies := map[string]string{
		ingress.appHosts[0]:         "first-app-body",
		ingress.appHosts[1]:         "second-app-body",
		ingress.wildcardServiceHost: "wildcard-service-body",
		ingress.exactServiceHost:    "exact-service-body",
	}
	for _, tc := range []struct{ name, sni, host string }{
		{"app to service", ingress.appHosts[0], ingress.wildcardServiceHost},
		{"service to app", ingress.wildcardServiceHost, ingress.appHosts[0]},
		{"app to app", ingress.appHosts[0], ingress.appHosts[1]},
		{"service to service", ingress.wildcardServiceHost, ingress.exactServiceHost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connection := ingress.connect(t, admittedTestPeer, tc.sni, root, nil)
			connection.want(t, tc.sni, bodies[tc.sni])
			connection.want(t, tc.host, bodies[tc.host])
			connection.want(t, tc.sni, bodies[tc.sni])
		})
	}
}

func TestReusedConnectionRefusesOtherHostMismatches(t *testing.T) {
	ingress := newPrivateIngress(t)
	root := ingress.rotate(t, 101, ingress.wildcard)
	app, service := ingress.appHosts[0], ingress.wildcardServiceHost

	t.Run("SNI is covered but is not a known private host", func(t *testing.T) {
		connection := ingress.connect(t, admittedTestPeer, "unknown-host"+ingress.wildcard[1:], root, nil)
		connection.wantMisdirected(t, app)
		connection.wantMisdirected(t, service)
	})
	t.Run("host is outside the connection certificate", func(t *testing.T) {
		connection := ingress.connect(t, admittedTestPeer, app, root, nil)
		connection.wantMisdirected(t, ingress.exactServiceHost)
	})
	t.Run("host is unknown", func(t *testing.T) {
		connection := ingress.connect(t, admittedTestPeer, app, root, nil)
		connection.wantMisdirected(t, "unknown-host"+ingress.wildcard[1:])
		connection.wantMisdirected(t, "unlisted.evil.example")
	})
}

func TestReusedConnectionFollowsItsOwnCertificateAcrossRotation(t *testing.T) {
	ingress := newPrivateIngress(t)
	app, service := ingress.appHosts[0], ingress.exactServiceHost
	broadRoot := ingress.rotate(t, 101, ingress.wildcard, service)
	broad := ingress.connect(t, admittedTestPeer, app, broadRoot, nil)

	narrowRoot := ingress.rotate(t, 202, ingress.wildcard)
	narrow := ingress.connect(t, admittedTestPeer, app, narrowRoot, nil)
	broad.want(t, service, "exact-service-body")
	narrow.wantMisdirected(t, service)

	ingress.rotate(t, 303, ingress.wildcard, service)
	narrow.wantMisdirected(t, service)
}

func TestReusedConnectionChecksAccessForEachRequestedHost(t *testing.T) {
	ingress := newPrivateIngress(t)
	root := ingress.rotate(t, 101, ingress.wildcard)
	app, service := ingress.appHosts[0], ingress.wildcardServiceHost

	t.Run("peer outside app admission", func(t *testing.T) {
		connection := ingress.connect(t, strangerTestPeer, service, root, nil)
		connection.want(t, service, "wildcard-service-body")
		if got := connection.get(t, app, nil); got.status != http.StatusNotFound || got.body == "first-app-body" {
			t.Fatalf("app for an unadmitted peer = %+v, want 404", got)
		}
	})
	t.Run("cross-site request to a service", func(t *testing.T) {
		connection := ingress.connect(t, admittedTestPeer, app, root, nil)
		connection.want(t, app, "first-app-body")
		got := connection.get(t, service, map[string]string{"Origin": "https://" + app})
		if got.status != http.StatusForbidden {
			t.Fatalf("service request from the app origin = %+v, want 403", got)
		}
	})
}

// A resumed session would hide the certificate the client accepted, so a
// browser returning with a cached session would get 421 again.
func TestReturningClientReusesItsConnection(t *testing.T) {
	ingress := newPrivateIngress(t)
	root := ingress.rotate(t, 101, ingress.wildcard)
	app, service := ingress.appHosts[0], ingress.wildcardServiceHost
	sessions := tls.NewLRUClientSessionCache(1)
	for visit := range 2 {
		connection := ingress.connect(t, admittedTestPeer, app, root, sessions)
		if connection.state.DidResume {
			t.Fatalf("visit %d resumed a TLS session", visit)
		}
		connection.want(t, app, "first-app-body")
		connection.want(t, service, "wildcard-service-body")
	}
}
