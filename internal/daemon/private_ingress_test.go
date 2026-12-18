package daemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/apps"
	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/privatetls"
	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/transport"
)

const (
	admittedTestPeer = "100.64.0.9"
	strangerTestPeer = "100.64.0.10"
)

// privateIngress is the real private HTTPS listener with two static private
// services and two static temporary apps behind it. It holds no certificate
// until rotate caches one.
type privateIngress struct {
	addr string
	// wildcard covers both apps and wildcardServiceHost, never exactServiceHost.
	wildcard            string
	wildcardServiceHost string
	exactServiceHost    string
	appHosts            []string
	cachePEM            func(context.Context, []byte, []byte) (string, error)
}

func newPrivateIngress(t *testing.T) *privateIngress {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("PROXY v1 peer UID authentication test requires Linux or Darwin")
	}
	domains := domainpolicy.Domains()
	if len(domains) < 2 {
		t.Fatalf("expected at least 2 configured test domains, got %v", domains)
	}
	ingress := &privateIngress{
		wildcard:            "*." + domains[0],
		wildcardServiceHost: "docs." + domains[0],
		exactServiceHost:    "fregat." + domains[1],
	}
	stateDir := compactSocketTempDir(t)
	_, meshKey, err := identity.LoadOrCreate(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	ownerID := base64.RawURLEncoding.EncodeToString(meshKey.Public().(ed25519.PublicKey))
	store, err := storage.Open(context.Background(), filepath.Join(stateDir, databaseName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	registry, err := meshserve.NewRegistryWithReservedPrefix([]meshserve.Service{
		{Name: "docs", Kind: meshserve.Static, Target: staticTestSite(t, "wildcard-service-body"), PrivateHost: ingress.wildcardServiceHost},
		{Name: "fregat", Kind: meshserve.Static, Target: staticTestSite(t, "exact-service-body"), PrivateHost: ingress.exactServiceHost},
	}, "/mesh")
	if err != nil {
		t.Fatal(err)
	}
	tlsMgr := ingress.newTLSManager(t, stateDir, domains)
	networkOwners := func(_ context.Context, ip netip.Addr) ([]string, error) {
		if ip == netip.MustParseAddr(admittedTestPeer) {
			return []string{ownerID}, nil
		}
		return nil, nil
	}
	holder, err := apps.NewHolder(context.Background(), apps.HolderConfig{
		Store:         store,
		Key:           meshKey,
		DataRoot:      filepath.Join(t.TempDir(), "apps-data"),
		ViewHostReady: func(host string) bool { return tlsMgr.ViewHostReady(host, time.Now()) },
		ClientIP:      appClientAddress,
		NetworkOwners: networkOwners,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(holder.Close)
	ingress.rotate(t, 1, ingress.wildcard)
	for _, body := range []string{"first-app-body", "second-app-body"} {
		ingress.appHosts = append(ingress.appHosts, publishStaticTestApp(t, holder, body)+"."+domains[0])
	}
	appRouter := newPrivateAppsRouter(holder, networkOwners)
	registry.SetAppHostRouter(appRouter)

	ingress.serve(t, ListenerConfig{
		StateDir:           stateDir,
		HTTPSProxyProtocol: true,
		WebSocketPath:      "/mesh",
		HTTPHandler:        registry,
		PrivateServiceHost: registry.HasPrivateHost,
		PrivateAppHost:     appRouter.HasHost,
		TLSConfig:          tlsMgr.TLSConfig(),
	})
	return ingress
}

func (p *privateIngress) newTLSManager(t *testing.T, stateDir string, domains []string) *privatetls.Manager {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "cf.token")
	if err := os.WriteFile(tokenFile, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manager, err := privatetls.NewManager(privatetls.ManagerOptions{
		StateDir: stateDir,
		Config: privatetls.Config{
			Environment: privatetls.EnvironmentLive,
			Email:       "test@mesh.test",
			AcceptTerms: true,
			SANs:        []string{p.wildcard, p.exactServiceHost},
			Zones: []privatetls.ZoneConfig{
				{Domain: domains[0], TokenFile: tokenFile},
				{Domain: domains[1], TokenFile: tokenFile},
			},
		},
		OnCache: func(fn func(context.Context, []byte, []byte) (string, error)) { p.cachePEM = fn },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	manager.MarkIngressReady()
	return manager
}

func (p *privateIngress) serve(t *testing.T, cfg ListenerConfig) {
	t.Helper()
	httpsListener, httpsPort := newTCPListener(t, "127.0.0.1:0")
	unixListener, _ := newTCPListener(t, "127.0.0.1:0")
	cfg.HTTPSPort = httpsPort
	noopHandler := func(context.Context, transport.Conn) error { return nil }
	normalized, err := validateListenerConfig(context.Background(), cfg, noopHandler)
	if err != nil {
		t.Fatal(err)
	}
	normalized.proxyForwarderUIDs = []uint32{proxyTestUID(t)}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serveBoundListeners(runCtx, cancel, normalized, noopHandler, unixListener, nil, httpsListener)
	}()
	t.Cleanup(func() {
		cancel()
		if err := waitRuntime(t, done); err != nil {
			t.Error(err)
		}
	})
	p.addr = httpsListener.Addr().String()
}

// rotate replaces the listener's certificate with one covering names.
func (p *privateIngress) rotate(t *testing.T, serial int64, names ...string) []byte {
	t.Helper()
	certPEM, keyPEM := daemonTestMultiSANKeyPair(t, serial, time.Now().UTC(), names...)
	if _, err := p.cachePEM(context.Background(), certPEM, keyPEM); err != nil {
		t.Fatal(err)
	}
	return certPEM
}

func staticTestSite(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func publishStaticTestApp(t *testing.T, holder *apps.Holder, body string) string {
	t.Helper()
	var archive bytes.Buffer
	digest, err := apps.Pack(context.Background(), staticTestSite(t, body), &archive, 0)
	if err != nil {
		t.Fatal(err)
	}
	begun, err := holder.Handle(context.Background(), apps.Request{Action: "upload.begin"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Handle(context.Background(), apps.Request{
		Action: "upload.chunk", UploadID: begun.UploadID, Offset: 0, Data: archive.Bytes(),
	}); err != nil {
		t.Fatal(err)
	}
	created, err := holder.Handle(context.Background(), apps.Request{
		Action: "create", Kind: "static", UploadID: begun.UploadID, Digest: digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	return created.App.ID
}
