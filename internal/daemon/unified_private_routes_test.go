package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/apps"
	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/privatetls"
	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/worker"
)

func TestUnifiedPrivateListenerServesBothCustomDomainsAndRotatesTLS(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("PROXY v1 peer UID authentication test requires Linux")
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

	// Create a static private service on the second configured custom domain (old.test)
	// alongside temporary apps on the primary domain (mesh.test) through the single listener.
	domains := domainpolicy.Domains()
	if len(domains) < 2 {
		t.Fatalf("expected at least 2 configured test domains, got %v", domains)
	}
	appDomain := domains[0]
	serviceDomain := domains[1]
	serviceHost := "fregat." + serviceDomain

	fregatDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fregatDir, "index.html"), []byte("fregat-private-service"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := meshserve.Service{
		Name:        "fregat",
		Kind:        meshserve.Static,
		Target:      fregatDir,
		PrivateHost: serviceHost,
	}
	registry, err := meshserve.NewRegistryWithReservedPrefix([]meshserve.Service{svc}, "/mesh")
	if err != nil {
		t.Fatal(err)
	}

	tokenFile := filepath.Join(t.TempDir(), "cf.token")
	if err := os.WriteFile(tokenFile, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wildcardApps := "*." + appDomain
	var cachePEM func(context.Context, []byte, []byte) (string, error)
	tlsMgr, err := privatetls.NewManager(privatetls.ManagerOptions{
		StateDir: stateDir,
		Config: privatetls.Config{
			Environment: privatetls.EnvironmentLive,
			Email:       "test@mesh.test",
			AcceptTerms: true,
			SANs:        []string{wildcardApps, serviceHost},
			Zones: []privatetls.ZoneConfig{
				{Domain: appDomain, TokenFile: tokenFile},
				{Domain: serviceDomain, TokenFile: tokenFile},
			},
		},
		OnCache: func(fn func(context.Context, []byte, []byte) (string, error)) { cachePEM = fn },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tlsMgr.Close)
	tlsMgr.MarkIngressReady()

	now := time.Now().UTC()
	cert1PEM, key1PEM := daemonTestMultiSANKeyPair(t, 101, now, wildcardApps, serviceHost)
	if _, err := cachePEM(context.Background(), cert1PEM, key1PEM); err != nil {
		t.Fatal(err)
	}

	networkOwners := func(_ context.Context, ip netip.Addr) ([]string, error) {
		if ip == netip.MustParseAddr("100.64.0.9") {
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

	// Publish one temporary static app through the unified Holder.
	appSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(appSrc, "index.html"), []byte("temp-app-body"), 0o600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	digest, err := apps.Pack(context.Background(), appSrc, &archive, 0)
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
	appHost := created.App.ID + "." + appDomain

	appRouter := newPrivateAppsRouter(holder, networkOwners)
	registry.SetAppHostRouter(appRouter)

	httpsListener, httpsPort := newTCPListener(t, "127.0.0.1:0")
	unixListener, _ := newTCPListener(t, "127.0.0.1:0")
	cfg := ListenerConfig{
		StateDir:           stateDir,
		HTTPSPort:          httpsPort,
		HTTPSProxyProtocol: true,
		WebSocketPath:      "/mesh",
		HTTPHandler:        registry,
		PrivateServiceHost: registry.HasPrivateHost,
		PrivateAppHost:     appRouter.HasHost,
		TLSConfig:          tlsMgr.TLSConfig(),
	}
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

	addr := httpsListener.Addr().String()
	// 1. Both custom domains (serviceHost and <app>.mesh.test) serve on the single listener.
	status, body, serial := proxyHTTPSRequest(t, addr, serviceHost, serviceHost, cert1PEM)
	if status != http.StatusOK || body != "fregat-private-service" || serial != 101 {
		t.Fatalf("fregat response: status=%d body=%q serial=%d", status, body, serial)
	}
	status, body, serial = proxyHTTPSRequest(t, addr, appHost, appHost, cert1PEM)
	if status != http.StatusOK || body != "temp-app-body" || serial != 101 {
		t.Fatalf("app response: status=%d body=%q serial=%d", status, body, serial)
	}
	// 2. Host != SNI is rejected with 421 Misdirected Request.
	status, _, _ = proxyHTTPSRequest(t, addr, serviceHost, appHost, cert1PEM)
	if status != http.StatusMisdirectedRequest {
		t.Fatalf("mismatched SNI/Host status = %d, want 421", status)
	}
	// 3. Unknown SNI is rejected during TLS handshake without triggering issuance.
	conn, err := net.DialTimeout("tcp4", addr, runtimeTestTimeout)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "PROXY TCP4 100.64.0.9 127.0.0.1 40000 443\r\n")
	tlsBad := tls.Client(conn, &tls.Config{MinVersion: tls.VersionTLS12, ServerName: "unlisted.evil.example", InsecureSkipVerify: true}) //nolint:gosec // testing unknown SNI rejection
	if err := tlsBad.Handshake(); err == nil {
		_ = tlsBad.Close()
		t.Fatal("unknown SNI handshake unexpectedly succeeded")
	}
	_ = conn.Close()

	// 4. Rotate CertMagic certificate live without restarting the listener.
	cert2PEM, key2PEM := daemonTestMultiSANKeyPair(t, 202, now, wildcardApps, serviceHost)
	if _, err := cachePEM(context.Background(), cert2PEM, key2PEM); err != nil {
		t.Fatal(err)
	}
	status, body, serial = proxyHTTPSRequest(t, addr, appHost, appHost, cert2PEM)
	if status != http.StatusOK || body != "temp-app-body" || serial != 202 {
		t.Fatalf("rotated app response: status=%d body=%q serial=%d", status, body, serial)
	}
	status, body, serial = proxyHTTPSRequest(t, addr, serviceHost, serviceHost, cert2PEM)
	if status != http.StatusOK || body != "fregat-private-service" || serial != 202 {
		t.Fatalf("rotated fregat response: status=%d body=%q serial=%d", status, body, serial)
	}
}

func proxyHTTPSRequest(t *testing.T, addr, sni, host string, rootPEM []byte) (int, string, int64) {
	t.Helper()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(rootPEM) {
		t.Fatal("append root cert")
	}
	raw, err := net.DialTimeout("tcp4", addr, runtimeTestTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetDeadline(time.Now().Add(runtimeTestTimeout))
	if _, err := io.WriteString(raw, "PROXY TCP4 100.64.0.9 127.0.0.1 40000 443\r\n"); err != nil {
		t.Fatal(err)
	}
	tlsConn := tls.Client(raw, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: sni})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("TLS handshake for %s: %v", sni, err)
	}
	serial := tlsConn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
	if _, err := io.WriteString(tlsConn, "GET / HTTP/1.1\r\nHost: "+host+"\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tlsConn), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body), serial
}

func daemonTestMultiSANKeyPair(t *testing.T, serial int64, now time.Time, dnsNames ...string) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: dnsNames[0]},
		DNSNames:              dnsNames,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(90 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func TestLegacyCutoverStopsOnlyVerifiedAppWorkersAndImportsState(t *testing.T) {
	stateDir := compactSocketTempDir(t)
	sessionsDir := filepath.Join(stateDir, sessionsDirectoryName)
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(context.Background(), filepath.Join(stateDir, databaseName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	_, meshKey, err := identity.LoadOrCreate(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	ownerID := base64.RawURLEncoding.EncodeToString(meshKey.Public().(ed25519.PublicKey))

	// Create two exited/marker session directories: one legacy app worker and one personal session.
	legacyAppSession := filepath.Join(sessionsDir, "LAPP1")
	personalSession := filepath.Join(sessionsDir, "PERS1")
	for _, dir := range []string{legacyAppSession, personalSession} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := worker.WriteMeta(dir, worker.Meta{
			ID: filepath.Base(dir), PID: 999999, State: worker.StateExited, Command: []string{"true"}, Cwd: stateDir,
		}); err != nil {
			t.Fatal(err)
		}
	}
	ownerMarker := "app 7k3d\n0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(filepath.Join(sessionsDir, paths.Owner("LAPP1")), []byte(ownerMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed legacy apps.edge, apps.origin, and browser-auth-v1.
	now := time.Now().UTC()
	edgeJSON, _ := json.Marshal(map[string]any{
		"apps": map[string]any{
			"7k3d": map[string]any{
				"id": "7k3d", "owner": ownerID, "kind": "static", "status": "active",
				"ready": true, "revision": "rev1", "generation": 1, "expiresAt": now.Add(time.Hour),
			},
		},
		"owners": map[string]any{},
	})
	originJSON, _ := json.Marshal(map[string]any{
		"launched": map[string]any{
			"7k3d": []map[string]any{
				{"id": "LAPP1", "label": "app 7k3d", "token": "0123456789abcdef0123456789abcdef", "gen": 1},
			},
		},
		"apps": map[string]any{
			"7k3d": map[string]any{"root": filepath.Join(t.TempDir(), "ws"), "phase": "ready"},
		},
	})
	if err := store.SaveAppState(context.Background(), "apps.edge", edgeJSON); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAppState(context.Background(), "apps.origin", originJSON); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAppState(context.Background(), "browser-auth-v1", []byte(`{"browsers":{}}`)); err != nil {
		t.Fatal(err)
	}

	lc := &lifecycle{sessionsDir: sessionsDir}
	if err := runLegacyAppCutover(context.Background(), store, lc, ownerID, now); err != nil {
		t.Fatalf("legacy cutover failed: %v", err)
	}
	// Legacy owner marker removed, personal session untouched!
	if _, err := os.Stat(filepath.Join(sessionsDir, paths.Owner("LAPP1"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy app worker .owner still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(personalSession, "meta.json")); err != nil {
		t.Fatalf("personal session was disrupted: %v", err)
	}
	// Imported app row exists and browser-auth-v1 survived intact.
	row, ok, err := store.GetApp(context.Background(), "7k3d")
	if err != nil || !ok || row.OwnerID != ownerID {
		t.Fatalf("imported app row = %+v ok=%v err=%v", row, ok, err)
	}
	authBlob, err := store.LoadAppState(context.Background(), "browser-auth-v1")
	if err != nil || string(authBlob) != `{"browsers":{}}` {
		t.Fatalf("browser-auth-v1 = %q err=%v", string(authBlob), err)
	}
	// Legacy edge/origin blobs deleted.
	if blob, _ := store.LoadAppState(context.Background(), "apps.edge"); len(blob) != 0 {
		t.Fatal("apps.edge was not deleted after cutover")
	}
}

type attributedFakeSessions struct {
	fakeDemandSessions
	procs []int
	err   error
}

func (f *attributedFakeSessions) sessionProcesses(context.Context, string) ([]int, error) {
	return f.procs, f.err
}

func TestDemandReadinessRequiresPositiveSocketAttribution(t *testing.T) {
	fake := &attributedFakeSessions{procs: []int{4242}}
	mgr := newDemandManager(t.Context(), fake, nil)
	mgr.poll = 5 * time.Millisecond
	mgr.dial = func(context.Context, string) error { return nil }

	svc := meshserve.Service{
		Name:   "app:7k3d",
		Kind:   meshserve.Proxy,
		Target: "18080",
		Demand: &meshserve.Demand{Command: "srv", ReadyTimeout: 80 * time.Millisecond},
	}

	// 1. Incomplete observation keeps route unready until timeout.
	mgr.verifyListeners = func(context.Context, func() ([]int, error), []uint16) (map[uint16]sockdiag.AttributedListener, error) {
		return nil, sockdiag.ErrIncompleteObservation
	}
	if err := mgr.awaitReady(t.Context(), svc, "S1"); err == nil {
		t.Fatal("awaitReady marked route ready despite ErrIncompleteObservation")
	}

	// 2. ListenerFault fails readiness immediately.
	mgr.verifyListeners = func(context.Context, func() ([]int, error), []uint16) (map[uint16]sockdiag.AttributedListener, error) {
		return nil, sockdiag.ListenerFault("binds wildcard 0.0.0.0:18080")
	}
	err := mgr.awaitReady(t.Context(), svc, "S2")
	if err == nil || !strings.Contains(err.Error(), "0.0.0.0:18080") {
		t.Fatalf("ListenerFault error = %v", err)
	}

	// 3. Positive loopback attribution succeeds and caches listener identity.
	var calls atomic.Int32
	mgr.verifyListeners = func(_ context.Context, _ func() ([]int, error), ports []uint16) (map[uint16]sockdiag.AttributedListener, error) {
		if calls.Add(1) == 1 {
			return nil, sockdiag.ErrNoListener
		}
		return map[uint16]sockdiag.AttributedListener{
			ports[0]: {Address: netip.MustParseAddrPort("127.0.0.1:18080"), Own: true, Identity: 9001},
		}, nil
	}
	if err := mgr.awaitReady(t.Context(), svc, "S3"); err != nil {
		t.Fatalf("positive attribution failed: %v", err)
	}
	mgr.mu.Lock()
	got := mgr.verified["app:7k3d"]
	mgr.mu.Unlock()
	if got.sessionID != "S3" || got.ports[18080].Identity != 9001 {
		t.Fatalf("cached verified listener = %+v", got)
	}
}
