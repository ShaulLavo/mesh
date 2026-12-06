package daemon

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"testing"

	"github.com/shaul/mesh/internal/sshd"
)

func TestReadinessRequiresEveryConfiguredListenerAndSetup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := daemonReadiness{ctx: ctx, expected: configuredListeners(7337, 2222, 8443, 2)}
	for range 5 {
		start, _ := r.check()
		start()
		start()
	}
	if r.ready() {
		t.Fatal("listeners alone do not complete setup")
	}
	r.setup.Store(true)
	if r.ready() {
		t.Fatal("five of six configured listeners must not be ready")
	}
	start, stop := r.check()
	start()
	if !r.ready() {
		t.Fatal("all six listeners and completed setup must be ready")
	}
	stop()
	if r.ready() {
		t.Fatal("a listener that stopped must make the daemon unready")
	}
	start, _ = r.check()
	start()
	cancel()
	if r.ready() {
		t.Fatal("a shutting down daemon must be unready")
	}
}

func TestReadinessCountsConfiguredPortsEvenWithoutDiscoveredAddresses(t *testing.T) {
	r := daemonReadiness{ctx: t.Context(), expected: configuredListeners(7337, 2222, 0, 0)}
	r.setup.Store(true)
	unix, _ := r.check()
	unix()
	if r.ready() {
		t.Fatal("Unix control alone cannot satisfy configured Tailnet and SSH ports")
	}
}

func TestControlReadinessRequiresAnAnswerFromTheControlRoute(t *testing.T) {
	server := httptest.NewServer(newWebSocketServer(t.Context(), listenerConfig{webSocketPath: "/mesh"}, nil).Handler)
	defer server.Close()
	if !respondsOnControl(t.Context(), server.URL+"/mesh") {
		t.Fatal("the actual control HTTP handler did not satisfy its readiness probe")
	}
	if respondsOnControl(t.Context(), server.URL+"/other") {
		t.Fatal("a reply from another HTTP route satisfied the control probe")
	}

	idle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer idle.Close()
	ctx, cancel := context.WithTimeout(t.Context(), listenerProbeBudget)
	defer cancel()
	if respondsOnControl(ctx, idle.URL+"/mesh") {
		t.Fatal("the bound but nonresponsive HTTP endpoint satisfied readiness")
	}
}

func TestSelfDialableTailnetAddress(t *testing.T) {
	cases := []struct {
		name string
		goos string
		addr string
		want bool
	}{
		{name: "darwin skips Tailscale IPv6", goos: "darwin", addr: "fd7a:115c:a1e0::1", want: false},
		{name: "darwin probes Tailscale IPv4", goos: "darwin", addr: "100.64.0.1", want: true},
		{name: "darwin probes IPv4-mapped Tailscale IPv4", goos: "darwin", addr: "::ffff:100.64.0.1", want: true},
		{name: "darwin probes IPv6 loopback", goos: "darwin", addr: "::1", want: true},
		{name: "darwin probes non-Tailscale IPv6", goos: "darwin", addr: "fd00::1", want: true},
		{name: "linux probes Tailscale IPv6", goos: "linux", addr: "fd7a:115c:a1e0::1", want: true},
		{name: "linux probes Tailscale IPv4", goos: "linux", addr: "100.64.0.2", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := selfDialableTailnetAddress(tc.goos, netip.MustParseAddr(tc.addr))
			if got != tc.want {
				t.Fatalf("selfDialableTailnetAddress(%q, %q) = %v, want %v", tc.goos, tc.addr, got, tc.want)
			}
		})
	}
}

func TestDarwinReadinessSkipsTailscaleIPv6SelfDialWhileKeepingAcceptCount(t *testing.T) {
	control := httptest.NewServer(newWebSocketServer(t.Context(), listenerConfig{webSocketPath: "/mesh"}, nil).Handler)
	defer control.Close()
	controlAddr := netip.MustParseAddrPort(control.Listener.Addr().String())
	sshListener, closeSSH := startBannerListener(t, "SSH-2.0-Go\r\n")
	defer closeSSH()

	tailscaleIPv6 := netip.MustParseAddr("fd7a:115c:a1e0::1")
	cfg := listenerConfig{
		tailnetAddrs:  []netip.Addr{controlAddr.Addr(), tailscaleIPv6},
		tailnetPort:   controlAddr.Port(),
		webSocketPath: "/mesh",
		sshConfigs: []sshd.Config{
			{Addr: sshListener.Addr().String()},
			{Addr: net.JoinHostPort(tailscaleIPv6.String(), strconv.Itoa(int(controlAddr.Port())))},
		},
	}

	darwin := &daemonReadiness{ctx: t.Context(), expected: configuredListeners(controlAddr.Port(), 2222, 0, len(cfg.tailnetAddrs))}
	darwin.addNetworkProbesForOS("darwin", cfg)
	if len(darwin.probes) != 2 {
		t.Fatalf("darwin registered %d network probes, want 2 (IPv4 control and SSH)", len(darwin.probes))
	}
	darwin.setup.Store(true)
	stops := make([]func(), 0, darwin.expected)
	for range darwin.expected {
		start, stop := darwin.check()
		start()
		stops = append(stops, stop)
	}
	if !darwin.ready() {
		t.Fatal("darwin readiness failed despite reachable IPv4 listeners and all five active accept loops")
	}
	// Stopping one active listener (such as an IPv6 listener) must still fail readiness.
	stops[len(stops)-1]()
	if darwin.ready() {
		t.Fatal("darwin readiness stayed true after an active listener stopped")
	}

	linux := &daemonReadiness{ctx: t.Context(), expected: configuredListeners(controlAddr.Port(), 2222, 0, len(cfg.tailnetAddrs))}
	linux.addNetworkProbesForOS("linux", cfg)
	if len(linux.probes) != 4 {
		t.Fatalf("linux registered %d network probes, want 4 (IPv4 and IPv6 control and SSH)", len(linux.probes))
	}
	linux.setup.Store(true)
	for range linux.expected {
		start, _ := linux.check()
		start()
	}
	if linux.ready() {
		t.Fatal("linux readiness succeeded with an unreachable Tailscale IPv6 endpoint")
	}
}

func TestNetworkProbesKeepInvalidSSHAddressesFailClosed(t *testing.T) {
	r := &daemonReadiness{ctx: t.Context(), expected: 2}
	r.addNetworkProbesForOS("darwin", listenerConfig{
		sshConfigs: []sshd.Config{{Addr: "not-an-address"}},
	})
	if len(r.probes) != 1 {
		t.Fatalf("darwin dropped unparseable SSH probe address; got %d probes, want 1", len(r.probes))
	}
	r.setup.Store(true)
	for range r.expected {
		start, _ := r.check()
		start()
	}
	if r.ready() {
		t.Fatal("unparseable SSH probe address satisfied readiness")
	}
}

func startBannerListener(t *testing.T, banner string) (net.Listener, func()) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte(banner))
			_ = conn.Close()
		}
	}()
	return listener, func() {
		_ = listener.Close()
		<-done
	}
}
