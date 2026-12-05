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
	"time"
)

func (r *daemonReadiness) addHTTPSProbe(addr, name string, proxied bool) {
	r.probes = append(r.probes, func(ctx context.Context) bool {
		return respondsOnHTTPS(ctx, addr, name, proxied)
	})
}

func respondsOnHTTPS(ctx context.Context, addr, name string, proxied bool) bool {
	if name == "" {
		return false
	}
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
	if err != nil {
		return false
	}
	defer raw.Close() //nolint:errcheck // probe only
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	if proxied && !writeHTTPSProbeSource(raw) {
		return false
	}
	conn := tls.Client(raw, &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         name,
		InsecureSkipVerify: true, //nolint:gosec // the owned local endpoint is checked against its configured authority and certificate dates
		VerifyConnection:   checkProbeCertificate(name),
	})
	return checkHTTPSRefusal(conn, name)
}

func writeHTTPSProbeSource(conn net.Conn) bool {
	local, localOK := conn.LocalAddr().(*net.TCPAddr)
	remote, remoteOK := conn.RemoteAddr().(*net.TCPAddr)
	if !localOK || !remoteOK || !local.IP.IsLoopback() || !remote.IP.IsLoopback() {
		return false
	}
	// Authenticate through the real listener and report only our actual
	// loopback source, which the private HTTPS handler refuses.
	_, err := fmt.Fprintf(conn, "PROXY TCP4 %s %s %d %d\r\n", local.IP, remote.IP, local.Port, remote.Port)
	return err == nil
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
