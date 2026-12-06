package daemon

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const listenerProbeBudget = 350 * time.Millisecond

type daemonReadiness struct {
	probes   []func(context.Context) bool
	ctx      context.Context
	expected int32
	active   atomic.Int32
	setup    atomic.Bool
}

func (r *daemonReadiness) ready() bool {
	if r.ctx.Err() != nil || !r.setup.Load() || r.active.Load() != r.expected {
		return false
	}
	ctx, cancel := context.WithTimeout(r.ctx, listenerProbeBudget)
	defer cancel()
	for _, probe := range r.probes {
		if !probe(ctx) {
			return false
		}
	}
	return true
}

func (r *daemonReadiness) addNetworkProbes(cfg listenerConfig) {
	r.addNetworkProbesForOS(runtime.GOOS, cfg)
}

func (r *daemonReadiness) addNetworkProbesForOS(goos string, cfg listenerConfig) {
	for _, address := range cfg.tailnetAddrs {
		if !selfDialableTailnetAddress(goos, address) {
			continue
		}
		endpoint := url.URL{Scheme: "http", Host: net.JoinHostPort(address.String(), strconv.Itoa(int(cfg.tailnetPort))), Path: cfg.webSocketPath}
		r.probes = append(r.probes, func(ctx context.Context) bool { return respondsOnControl(ctx, endpoint.String()) })
	}
	for _, ssh := range cfg.sshConfigs {
		if addrPort, err := netip.ParseAddrPort(ssh.Addr); err == nil && !selfDialableTailnetAddress(goos, addrPort.Addr()) {
			continue
		}
		address := ssh.Addr
		r.probes = append(r.probes, func(ctx context.Context) bool { return respondsOnSSH(ctx, address) })
	}
}

func selfDialableTailnetAddress(goos string, address netip.Addr) bool {
	// macOS Tailscale assigns fd7a:115c:a1e0::/48 on utun; remote peers reach
	// those bound listeners while local TCP dials to the host's own address
	// time out. Binding and active Accept loops remain enforced by expected.
	return goos != "darwin" || !tailscaleIPv6Prefix.Contains(address.Unmap())
}

var controlProbeClient = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func respondsOnControl(ctx context.Context, endpoint string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	// The control handler rejects browser origins before key authorization.
	// This tests a reply on the real route without adding a trusted device.
	req.Header.Set("Origin", "https://mesh.invalid")
	res, err := controlProbeClient.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close() //nolint:errcheck // bounded read
	body, err := io.ReadAll(io.LimitReader(res.Body, 128))
	return err == nil && res.StatusCode == http.StatusForbidden && string(body) == browserControlRefusal+"\n"
}

func respondsOnSSH(ctx context.Context, address string) bool {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	defer conn.Close() //nolint:errcheck // probe only
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	banner, err := bufio.NewReader(io.LimitReader(conn, 256)).ReadString('\n')
	return err == nil && strings.HasPrefix(banner, "SSH-2.0-")
}

func (r *daemonReadiness) listener(listener net.Listener) (net.Listener, func()) {
	if r == nil {
		return listener, func() {}
	}
	start, stop := r.check()
	return &readinessListener{Listener: listener, start: start}, stop
}

func (r *daemonReadiness) check() (start, stop func()) {
	var once sync.Once
	var listening atomic.Bool
	return func() {
			once.Do(func() {
				listening.Store(true)
				r.active.Add(1)
			})
		}, func() {
			if listening.Load() {
				r.active.Add(-1)
			}
		}
}

type readinessListener struct {
	net.Listener
	start func()
}

func (l *readinessListener) Accept() (net.Conn, error) {
	l.start()
	return l.Listener.Accept() //nolint:wrapcheck // the listener owner adds its own error context
}

func configuredListeners(control, ssh, https uint16, addresses int) int32 {
	count := 1 // Unix
	if control != 0 {
		count += max(addresses, 1)
	}
	if ssh != 0 {
		count += max(addresses, 1)
	}
	if https != 0 {
		count++
	}
	return int32(count) //nolint:gosec // addresses is the local machine's discovered addresses
}
