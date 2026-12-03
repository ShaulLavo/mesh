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
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/apps"
	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/privatetls"
	"github.com/shaul/mesh/internal/protocol"
	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/tailnet"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/worker"
)

func TestUnifiedPrivateListenerServesBothCustomDomainsAndRotatesTLS(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("PROXY v1 peer UID authentication test requires Linux or Darwin")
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

func TestLegacyCutoverVerifiesExactTokenPreconditionsAndSetupClaims(t *testing.T) {
	t.Run("mutated durable token leaves worker and marker untouched", func(t *testing.T) {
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

		sessionDir := filepath.Join(sessionsDir, "LAPP2")
		if err := os.MkdirAll(sessionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := worker.WriteMeta(sessionDir, worker.Meta{
			ID: "LAPP2", PID: 999999, State: worker.StateExited, Command: []string{"true"}, Cwd: stateDir,
		}); err != nil {
			t.Fatal(err)
		}
		// Marker has a well-formed 32-hex token, but DIFFERENT from the durable claim token!
		markerPath := filepath.Join(sessionsDir, paths.Owner("LAPP2"))
		if err := os.WriteFile(markerPath, []byte("app 7k3d\nfedcba9876543210fedcba9876543210"), 0o600); err != nil {
			t.Fatal(err)
		}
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
					{"id": "LAPP2", "label": "app 7k3d", "token": "0123456789abcdef0123456789abcdef", "gen": 1},
				},
			},
			"apps": map[string]any{"7k3d": map[string]any{"root": filepath.Join(t.TempDir(), "ws"), "phase": "ready"}},
		})
		_ = store.SaveAppState(context.Background(), "apps.edge", edgeJSON)
		_ = store.SaveAppState(context.Background(), "apps.origin", originJSON)

		lc := &lifecycle{sessionsDir: sessionsDir}
		if err := runLegacyAppCutover(context.Background(), store, lc, ownerID, now); err != nil {
			t.Fatalf("cutover failed: %v", err)
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("marker with mismatched durable token was removed: %v", err)
		}
	})

	t.Run("failed cutover precondition leaves verified workers untouched", func(t *testing.T) {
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

		sessionDir := filepath.Join(sessionsDir, "LAPP3")
		if err := os.MkdirAll(sessionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := worker.WriteMeta(sessionDir, worker.Meta{
			ID: "LAPP3", PID: 999999, State: worker.StateExited, Command: []string{"true"}, Cwd: stateDir,
		}); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(sessionsDir, paths.Owner("LAPP3"))
		if err := os.WriteFile(markerPath, []byte("app 7k3d\n0123456789abcdef0123456789abcdef"), 0o600); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		originJSON, _ := json.Marshal(map[string]any{
			"launched": map[string]any{
				"7k3d": []map[string]any{
					{"id": "LAPP3", "label": "app 7k3d", "token": "0123456789abcdef0123456789abcdef", "gen": 1},
				},
			},
			// Unsettled pending signed envelope MUST fail precondition before stopping workers!
			"pending": map[string]any{"sequence": 1},
		})
		_ = store.SaveAppState(context.Background(), "apps.origin", originJSON)

		lc := &lifecycle{sessionsDir: sessionsDir}
		if err := runLegacyAppCutover(context.Background(), store, lc, ownerID, now); err == nil {
			t.Fatal("cutover with unsettled pending envelope unexpectedly succeeded")
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("verified worker marker was removed despite failed cutover precondition: %v", err)
		}
	})

	t.Run("invalid legacy upload ID fails preflight before stopping worker", func(t *testing.T) {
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

		sessionDir := filepath.Join(sessionsDir, "LAPP4")
		if err := os.MkdirAll(sessionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := worker.WriteMeta(sessionDir, worker.Meta{
			ID: "LAPP4", Label: "app 7k3d", PID: 999999, State: worker.StateExited, Command: []string{"true"}, Cwd: stateDir,
		}); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(sessionsDir, paths.Owner("LAPP4"))
		if err := os.WriteFile(markerPath, []byte("app 7k3d\n0123456789abcdef0123456789abcdef"), 0o600); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		originJSON, _ := json.Marshal(map[string]any{
			"launched": map[string]any{
				"7k3d": []map[string]any{
					{"id": "LAPP4", "label": "app 7k3d", "token": "0123456789abcdef0123456789abcdef", "gen": 1},
				},
			},
			// Invalid upload ID (>128 bytes) MUST fail typed preflight BEFORE stopping/unlinking LAPP4.
			"receipts": map[string]any{
				strings.Repeat("x", 129): map[string]any{
					"digest": "sha256:abc",
					"record": map[string]any{
						"id":         "7k3d",
						"owner":      ownerID,
						"expires_at": now.Add(time.Hour).Format(time.RFC3339),
					},
				},
			},
		})
		_ = store.SaveAppState(context.Background(), "apps.origin", originJSON)

		lc := &lifecycle{sessionsDir: sessionsDir}
		if err := runLegacyAppCutover(context.Background(), store, lc, ownerID, now); err == nil {
			t.Fatal("cutover with invalid legacy upload ID unexpectedly succeeded")
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("verified worker marker was removed despite invalid legacy upload ID: %v", err)
		}
	})

	t.Run("nonempty destination owner receipt fails preflight before stopping worker", func(t *testing.T) {
		checkCutoverNonemptyReceiptBlocked(t, false)
		checkCutoverNonemptyReceiptBlocked(t, true)
	})

	t.Run("setup worker without ownership claim evidence is untouched", func(t *testing.T) {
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

		// Create a session whose label happens to start with "app-setup " and is running,
		// with NO .owner marker / legacy claim. Calling lc.stopSession on a nil catalog
		// would panic if cutover tried to touch it!
		setupDir := filepath.Join(sessionsDir, "USERSETUP1")
		if err := os.MkdirAll(setupDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := worker.WriteMeta(setupDir, worker.Meta{
			ID: "USERSETUP1", Label: "app-setup my-personal-task", PID: os.Getpid(), State: worker.StateRunning, Command: []string{"sleep", "60"}, Cwd: stateDir,
		}); err != nil {
			t.Fatal(err)
		}

		lc := &lifecycle{sessionsDir: sessionsDir}
		if err := runLegacyAppCutover(context.Background(), store, lc, ownerID, time.Now().UTC()); err != nil {
			t.Fatalf("cutover failed: %v", err)
		}
		if err := stopVerifiedInterruptedSetupWorkers(context.Background(), lc, filepath.Join(stateDir, "apps-data")); err != nil {
			t.Fatalf("setup recovery failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(setupDir, "meta.json")); err != nil {
			t.Fatalf("unrelated app-setup session was disturbed: %v", err)
		}
	})
}

type attributedFakeSessions struct {
	fakeDemandSessions
	procs []int
	err   error
}

func (f *attributedFakeSessions) sessionProcesses(context.Context, string) ([]int, error) {
	return f.procs, f.err
}

func (f *attributedFakeSessions) exitRecordable(string) bool { return true }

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

func TestDemandReadinessIPv6LoopbackAndManagedProxyIdentityBinding(t *testing.T) {
	// Real IPv6 [::1] HTTP backend (NO IPv4 listener on this port!).
	ln6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	addr6 := ln6.Addr().(*net.TCPAddr).AddrPort()
	port := addr6.Port()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "ipv6-verified-backend")
		}),
		ReadHeaderTimeout: time.Second,
	}
	go func() { _ = srv.Serve(ln6) }()
	t.Cleanup(func() { _ = srv.Close() })

	fake := &attributedFakeSessions{fakeDemandSessions: *newFakeDemandSessions(), procs: []int{os.Getpid()}}
	mgr := newDemandManager(t.Context(), fake, nil)
	mgr.poll = 5 * time.Millisecond

	var activeIdentity atomic.Uint64
	activeIdentity.Store(7001)
	var rejectForeign atomic.Bool
	var ambiguous atomic.Bool
	mgr.verifyListeners = func(_ context.Context, _ func() ([]int, error), ports []uint16) (map[uint16]sockdiag.AttributedListener, error) {
		if ambiguous.Load() {
			return nil, sockdiag.ErrAmbiguousListener
		}
		if rejectForeign.Load() {
			return nil, sockdiag.ListenerFault("port replaced by foreign listener")
		}
		return map[uint16]sockdiag.AttributedListener{
			ports[0]: {Address: addr6, Own: true, Identity: activeIdentity.Load()},
		}, nil
	}

	svc := meshserve.Service{
		Name:   "v6app",
		Kind:   meshserve.Proxy,
		Target: strconv.Itoa(int(port)),
		Demand: &meshserve.Demand{Command: "srv", Cwd: t.TempDir(), ReadyTimeout: time.Second},
	}

	// 1. Ambiguous endpoint keeps route unready until timeout.
	ambiguousSvc := svc
	ambiguousDemand := *svc.Demand
	ambiguousDemand.ReadyTimeout = 100 * time.Millisecond
	ambiguousSvc.Demand = &ambiguousDemand
	ambiguous.Store(true)
	if err := mgr.awaitReady(t.Context(), ambiguousSvc, "S-amb"); err == nil {
		t.Fatal("awaitReady succeeded despite ErrAmbiguousListener")
	}
	ambiguous.Store(false)

	// 2. Real [::1] listener passes awaitReady (dialing [::1]:port, NOT 127.0.0.1!).
	if err := mgr.awaitReady(t.Context(), svc, "S-v6"); err != nil {
		t.Fatalf("awaitReady failed for real [::1] listener: %v", err)
	}

	// 3. Managed named route via serve.Registry proxies to verified [::1] listener identity.
	reg, err := meshserve.NewRegistryWithReservedPrefix([]meshserve.Service{svc}, "/mesh")
	if err != nil {
		t.Fatal(err)
	}
	reg.SetDemandGate(mgr, mgr.logger)
	mgr.Sync(reg.Services())

	req1 := httptest.NewRequest(http.MethodGet, "https://pc.mesh.test/v6app/", nil)
	rec1 := httptest.NewRecorder()
	reg.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK || rec1.Body.String() != "ipv6-verified-backend" {
		t.Fatalf("managed [::1] proxy response: code=%d body=%q", rec1.Code, rec1.Body.String())
	}

	// 4. If listener is replaced by a foreign process, managed named route refuses (502)!
	rejectForeign.Store(true)
	req2 := httptest.NewRequest(http.MethodGet, "https://pc.mesh.test/v6app/", nil)
	rec2 := httptest.NewRecorder()
	reg.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadGateway {
		t.Fatalf("replaced foreign listener response = %d, want 502", rec2.Code)
	}

	// 5. Re-verifying a new owned socket identity recovers cleanly with a fresh transport.
	rejectForeign.Store(false)
	activeIdentity.Store(7002)
	req3 := httptest.NewRequest(http.MethodGet, "https://pc.mesh.test/v6app/", nil)
	rec3 := httptest.NewRecorder()
	reg.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || rec3.Body.String() != "ipv6-verified-backend" {
		t.Fatalf("recovered owned listener response: code=%d body=%q", rec3.Code, rec3.Body.String())
	}
}

func TestPublisherRejectsIncompleteServingConfigAndUploadBeforeStaging(t *testing.T) {
	// 1. Daemon startup rejects --apps without private HTTPS / TLS / PROXY ingress.
	stateDir := compactSocketTempDir(t)
	if err := run(t.Context(), Config{StateDir: stateDir, EnableApps: true}, defaultRunOptions()); err == nil || !strings.Contains(err.Error(), "private HTTPS") {
		t.Fatalf("EnableApps without HTTPS = %v", err)
	}
	if err := run(t.Context(), Config{StateDir: stateDir, EnableApps: true, HTTPSPort: 8443}, defaultRunOptions()); err == nil || !strings.Contains(err.Error(), "private HTTPS") {
		t.Fatalf("EnableApps without TLS config = %v", err)
	}
	optsWithTLS := defaultRunOptions()
	optsWithTLS.tlsManager = installRunTestPrivateName(t, stateDir)
	t.Cleanup(optsWithTLS.tlsManager.Close)
	if err := run(t.Context(), Config{StateDir: stateDir, EnableApps: true, HTTPSPort: 8443}, optsWithTLS); err == nil || !strings.Contains(err.Error(), "PROXY") {
		t.Fatalf("EnableApps without PROXY ingress = %v", err)
	}

	// 2. appController rejects upload.begin BEFORE staging when publisher serving path is missing.
	var handleCalled atomic.Bool
	ctrl := &appController{
		holder: fakeAppControlTarget(func(context.Context, apps.Request) (apps.Result, error) {
			handleCalled.Store(true)
			return apps.Result{UploadID: strings.Repeat("a", 43)}, nil
		}),
		checkServing: func() error {
			return errors.New("app: publisher has no configured private HTTPS serving path")
		},
	}
	payload, _ := json.Marshal(apps.Request{Action: "upload.begin"})
	localCtx := context.WithValue(t.Context(), localClientKey{}, true)
	_, handled, err := ctrl.HandleControl(localCtx, protocol.Control{Type: protocol.TypeAppRequest, RequestID: "r1", App: payload})
	if !handled || err == nil || !strings.Contains(err.Error(), "serving path") {
		t.Fatalf("upload.begin without serving path = handled=%v err=%v", handled, err)
	}
	if handleCalled.Load() {
		t.Fatal("upload.begin invoked holder despite missing serving path")
	}

	// 3. Publisher rejects upload.begin until ingress is verified AND wildcard cert covers configured app domains.
	domains := domainpolicy.Domains()
	tokenFile := filepath.Join(t.TempDir(), "cf.token")
	if err := os.WriteFile(tokenFile, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var cachePEM func(context.Context, []byte, []byte) (string, error)
	wildcards := make([]string, 0, len(domains))
	zones := make([]privatetls.ZoneConfig, 0, len(domains))
	for _, domain := range domains {
		wildcards = append(wildcards, "*."+domain)
		zones = append(zones, privatetls.ZoneConfig{Domain: domain, TokenFile: tokenFile})
	}
	liveMgr, err := privatetls.NewManager(privatetls.ManagerOptions{
		StateDir: t.TempDir(),
		Config: privatetls.Config{
			Environment: privatetls.EnvironmentLive,
			Email:       "test@mesh.test",
			AcceptTerms: true,
			SANs:        wildcards,
			Zones:       zones,
		},
		OnCache: func(fn func(context.Context, []byte, []byte) (string, error)) { cachePEM = fn },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(liveMgr.Close)
	tlsRT := wrapPrivateTLSManager(liveMgr, time.Now)
	gatedCtrl := &appController{
		holder: fakeAppControlTarget(func(context.Context, apps.Request) (apps.Result, error) {
			return apps.Result{UploadID: strings.Repeat("b", 43)}, nil
		}),
		checkServing: func() error {
			return tlsRT.CheckAppServingReady(domains)
		},
	}
	// Before ingress verification and before wildcard cert is cached -> rejected.
	if _, _, err := gatedCtrl.HandleControl(localCtx, protocol.Control{Type: protocol.TypeAppRequest, RequestID: "r2", App: payload}); err == nil {
		t.Fatal("upload.begin succeeded before ingress and wildcard cert readiness")
	}
	// Exact leaf without wildcard SAN still rejected even after ingress ready.
	exactPEM, exactKey := daemonTestMultiSANKeyPair(t, 401, time.Now().UTC(), "mesh-probe."+domains[0])
	if _, err := cachePEM(t.Context(), exactPEM, exactKey); err != nil {
		t.Fatal(err)
	}
	liveMgr.MarkIngressReady()
	if _, _, err := gatedCtrl.HandleControl(localCtx, protocol.Control{Type: protocol.TypeAppRequest, RequestID: "r3", App: payload}); err == nil {
		t.Fatal("upload.begin succeeded with exact cert instead of wildcard cert")
	}
	// Caching the wildcard cert covering all configured app domains unlocks upload admission.
	wildPEM, wildKey := daemonTestMultiSANKeyPair(t, 402, time.Now().UTC(), wildcards...)
	if _, err := cachePEM(t.Context(), wildPEM, wildKey); err != nil {
		t.Fatal(err)
	}
	if _, handled, err := gatedCtrl.HandleControl(localCtx, protocol.Control{Type: protocol.TypeAppRequest, RequestID: "r4", App: payload}); !handled || err != nil {
		t.Fatalf("upload.begin after ingress + wildcard cert = handled=%v err=%v", handled, err)
	}
}

type fakeAppControlTarget func(context.Context, apps.Request) (apps.Result, error)

func (f fakeAppControlTarget) Handle(ctx context.Context, req apps.Request) (apps.Result, error) {
	return f(ctx, req)
}

func TestTailscaleServeRequiresLiveCertificatesBeforeSwitchingForward(t *testing.T) {
	domains := domainpolicy.Domains()
	tokenFile := filepath.Join(t.TempDir(), "cf.token")
	if err := os.WriteFile(tokenFile, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wildcard := "*.mesh." + domains[0]
	privateName := "pc.mesh." + domains[0]

	t.Run("staging manager refuses to switch Tailnet forward", func(t *testing.T) {
		stateDir := compactSocketTempDir(t)
		controlListener, controlPort := newTCPListener(t, "127.0.0.1:0")
		httpsListener, httpsPort := newTCPListener(t, "127.0.0.1:0")

		var cachePEM func(context.Context, []byte, []byte) (string, error)
		stagingMgr, err := privatetls.NewManager(privatetls.ManagerOptions{
			StateDir: stateDir,
			Config: privatetls.Config{
				Environment:  privatetls.EnvironmentStaging,
				Email:        "test@mesh.test",
				AcceptTerms:  true,
				SANs:         []string{wildcard},
				PrivateNames: []string{privateName},
				Zones:        []privatetls.ZoneConfig{{Domain: domains[0], TokenFile: tokenFile}},
			},
			OnCache: func(fn func(context.Context, []byte, []byte) (string, error)) { cachePEM = fn },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stagingMgr.Close)
		certPEM, keyPEM := daemonTestMultiSANKeyPair(t, 301, time.Now().UTC(), wildcard)
		if _, err := cachePEM(t.Context(), certPEM, keyPEM); err != nil {
			t.Fatal(err)
		}

		var switched atomic.Bool
		opts := defaultRunOptions()
		opts.tlsManager = stagingMgr
		opts.listen = useTCPListeners(controlListener, httpsListener)
		opts.discoverSelf = func(context.Context) (tailnet.Peer, error) {
			return tailnet.Peer{Addrs: []string{"127.0.0.1"}}, nil
		}
		opts.validateServeAddresses = func([]string) error { return nil }
		opts.runCommand = func(context.Context, string, ...string) ([]byte, error) {
			switched.Store(true)
			return nil, nil
		}
		err = run(t.Context(), Config{
			StateDir: stateDir, TailnetPort: controlPort, HTTPSPort: httpsPort, TailscaleServe: true,
		}, opts)
		if err == nil || !strings.Contains(err.Error(), "staging") {
			t.Fatalf("staging TailscaleServe error = %v", err)
		}
		if switched.Load() {
			t.Fatal("Tailnet forward switched despite staging-only certificate manager")
		}
	})

	t.Run("waits until live certificate covers configured authorities", func(t *testing.T) {
		stateDir := compactSocketTempDir(t)
		controlListener, controlPort := newTCPListener(t, "127.0.0.1:0")
		httpsListener, httpsPort := newTCPListener(t, "127.0.0.1:0")

		var cachePEM func(context.Context, []byte, []byte) (string, error)
		liveMgr, err := privatetls.NewManager(privatetls.ManagerOptions{
			StateDir: stateDir,
			Config: privatetls.Config{
				Environment:  privatetls.EnvironmentLive,
				Email:        "test@mesh.test",
				AcceptTerms:  true,
				SANs:         []string{wildcard},
				PrivateNames: []string{privateName},
				Zones:        []privatetls.ZoneConfig{{Domain: domains[0], TokenFile: tokenFile}},
			},
			OnCache: func(fn func(context.Context, []byte, []byte) (string, error)) { cachePEM = fn },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(liveMgr.Close)

		// Initially NO cert is cached: Tailnet forward MUST wait, then switch only after cert is cached!
		var certSeeded atomic.Bool
		var switchedBeforeCert atomic.Bool
		switchedCh := make(chan struct{}, 1)
		opts := defaultRunOptions()
		opts.tlsManager = liveMgr
		opts.tailscaleTimeout = 2 * time.Second
		opts.listen = useTCPListeners(controlListener, httpsListener)
		opts.discoverSelf = func(context.Context) (tailnet.Peer, error) {
			return tailnet.Peer{Addrs: []string{"127.0.0.1"}}, nil
		}
		opts.validateServeAddresses = func([]string) error { return nil }
		opts.verifyServeForward = func(context.Context, uint16) error { return nil }
		opts.runCommand = func(context.Context, string, ...string) ([]byte, error) {
			if !certSeeded.Load() {
				switchedBeforeCert.Store(true)
			}
			select {
			case switchedCh <- struct{}{}:
			default:
			}
			return nil, nil
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- run(ctx, Config{
				StateDir: stateDir, TailnetPort: controlPort, HTTPSPort: httpsPort, TailscaleServe: true,
			}, opts)
		}()

		// Confirm forward has NOT switched while live cert is missing.
		select {
		case <-switchedCh:
			t.Fatal("Tailnet forward switched before live cert was issued")
		case <-time.After(150 * time.Millisecond):
		}

		// Now seed the live cert covering the configured authority.
		certPEM, keyPEM := daemonTestMultiSANKeyPair(t, 302, time.Now().UTC(), wildcard)
		certSeeded.Store(true)
		if _, err := cachePEM(t.Context(), certPEM, keyPEM); err != nil {
			cancel()
			t.Fatal(err)
		}

		select {
		case <-switchedCh:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("Tailnet forward did not switch after live cert became ready")
		}
		if switchedBeforeCert.Load() {
			t.Fatal("Tailnet forward switched before live cert was cached")
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("daemon run error: %v", err)
		}
	})
}

func checkCutoverNonemptyReceiptBlocked(t *testing.T, sameOwner bool) {
	t.Helper()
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
	receiptOwner := ownerID
	if !sameOwner {
		_, otherKey, keyErr := identity.LoadOrCreate(t.TempDir())
		if keyErr != nil {
			t.Fatal(keyErr)
		}
		receiptOwner = base64.RawURLEncoding.EncodeToString(otherKey.Public().(ed25519.PublicKey))
	}
	// Seed a pre-existing typed owner receipt while app_registry_import is absent.
	if err := store.WithAppWriteTx(context.Background(), storage.AppWriteOptions{}, func(tx *sql.Tx) error {
		return storage.UpsertOwnerReceiptTx(context.Background(), tx, storage.AppOwnerReceipt{
			OwnerID:    receiptOwner,
			Sequence:   99,
			RequestID:  strings.Repeat("r", 43),
			BodyDigest: "sha256:existing",
			ResultJSON: []byte(`{"preserved":true}`),
		})
	}); err != nil {
		t.Fatal(err)
	}

	sessionDir := filepath.Join(sessionsDir, "LAPP5")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := worker.WriteMeta(sessionDir, worker.Meta{
		ID: "LAPP5", Label: "app 7k3d", PID: 999999, State: worker.StateExited, Command: []string{"true"}, Cwd: stateDir,
	}); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(sessionsDir, paths.Owner("LAPP5"))
	if err := os.WriteFile(markerPath, []byte("app 7k3d\n0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	originJSON, _ := json.Marshal(map[string]any{
		"launched": map[string]any{
			"7k3d": []map[string]any{
				{"id": "LAPP5", "label": "app 7k3d", "token": "0123456789abcdef0123456789abcdef", "gen": 1},
			},
		},
	})
	_ = store.SaveAppState(context.Background(), "apps.origin", originJSON)

	lc := &lifecycle{sessionsDir: sessionsDir}
	if err := runLegacyAppCutover(context.Background(), store, lc, ownerID, time.Now().UTC()); err == nil {
		t.Fatalf("sameOwner=%v: cutover with nonempty app_registry_owner_receipts unexpectedly succeeded", sameOwner)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("sameOwner=%v: verified worker marker was removed despite nonempty destination table: %v", sameOwner, err)
	}
	got, ok, err := store.GetOwnerReceipt(context.Background(), receiptOwner)
	if err != nil || !ok || got.Sequence != 99 {
		t.Fatalf("sameOwner=%v: existing receipt modified: got=%+v ok=%v err=%v", sameOwner, got, ok, err)
	}
}
