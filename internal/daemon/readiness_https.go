package daemon

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"
)

// localHTTPSListener feeds the live HTTPS server an in-process TLS connection.
// The connection has no forwarded identity and the normal HTTPS handler must
// refuse it. No socket or PROXY trust is added for the probe.
type localHTTPSListener struct {
	ctx    context.Context
	cancel context.CancelFunc
	queue  chan net.Conn
	addr   net.Addr
}

func newLocalHTTPSListener(ctx context.Context, addr net.Addr) *localHTTPSListener {
	ctx, cancel := context.WithCancel(ctx)
	return &localHTTPSListener{ctx: ctx, cancel: cancel, queue: make(chan net.Conn), addr: addr}
}

func (l *localHTTPSListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.queue:
		return conn, nil
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
}

func (l *localHTTPSListener) Close() error {
	l.cancel()
	return nil
}

func (l *localHTTPSListener) Addr() net.Addr { return l.addr }

func (l *localHTTPSListener) connect(ctx context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.queue <- server:
		return client, nil
	case <-ctx.Done():
	case <-l.ctx.Done():
	}
	_ = client.Close()
	_ = server.Close()
	return nil, errors.New("connect to the local HTTPS readiness listener: listener or probe closed")
}

func (r *daemonReadiness) addHTTPSProbe(ctx context.Context, addr net.Addr, name string, proxied bool) *localHTTPSListener {
	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr.String()) //nolint:wrapcheck // readiness turns a failed dial into an unhealthy sample
	}
	if !proxied {
		r.probes = append(r.probes, func(ctx context.Context) bool { return respondsOnHTTPS(ctx, name, dial) })
		return nil
	}
	// Verify that the actual bound socket processes an invalid PROXY prelude.
	// Then check a TLS/HTTP reply from the same server without impersonating a
	// trusted forwarder. A stalled accept loop cannot satisfy the first test.
	inProcess := newLocalHTTPSListener(ctx, addr)
	r.probes = append(r.probes, func(ctx context.Context) bool {
		return rejectsInvalidForward(ctx, dial) && respondsOnHTTPS(ctx, name, inProcess.connect)
	})
	return inProcess
}

type httpsProbeDial func(context.Context) (net.Conn, error)

func rejectsInvalidForward(ctx context.Context, dial httpsProbeDial) bool {
	conn, err := dial(ctx)
	if err != nil {
		return false
	}
	defer conn.Close() //nolint:errcheck // probe only
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := io.WriteString(conn, "PROXY UNKNOWN\r\n"); err != nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
		return false
	}
	var data [1]byte
	n, err := conn.Read(data[:])
	return ctx.Err() == nil && n == 0 && (errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET))
}

func respondsOnHTTPS(ctx context.Context, name string, dial httpsProbeDial) bool {
	if name == "" {
		return false
	}
	raw, err := dial(ctx)
	if err != nil {
		return false
	}
	defer raw.Close() //nolint:errcheck // probe only
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	conn := tls.Client(raw, &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         name,
		InsecureSkipVerify: true, //nolint:gosec // the owned local endpoint is checked against its configured authority and certificate dates
		VerifyConnection:   checkProbeCertificate(name),
	})
	return checkHTTPSRefusal(conn, name)
}

func checkProbeCertificate(name string) func(tls.ConnectionState) error {
	return func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errors.New("HTTPS readiness peer did not send a certificate")
		}
		leaf := state.PeerCertificates[0]
		now := time.Now()
		if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
			return errors.New("HTTPS readiness certificate is not currently valid")
		}
		if err := leaf.VerifyHostname(name); err != nil {
			return fmt.Errorf("HTTPS readiness certificate: %w", err)
		}
		return nil
	}
}

func checkHTTPSRefusal(conn net.Conn, host string) bool {
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", host); err != nil {
		return false
	}
	reader := bufio.NewReader(io.LimitReader(conn, 4096))
	reply, err := http.ReadResponse(reader, nil)
	if err != nil {
		return false
	}
	defer reply.Body.Close() //nolint:errcheck // bounded read
	body, err := io.ReadAll(io.LimitReader(reply.Body, 128))
	return err == nil && reply.StatusCode == http.StatusForbidden && string(body) == privateHTTPSSourceRefusal+"\n"
}
