package privatetls

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libdns/libdns"
)

type memoryDNSProvider struct {
	mu       sync.Mutex
	appended []libdns.RR
	deleted  []libdns.RR
	active   map[string]libdns.RR
}

func newMemoryDNSProvider() *memoryDNSProvider {
	return &memoryDNSProvider{active: map[string]libdns.RR{}}
}

func (p *memoryDNSProvider) AppendRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]libdns.Record, 0, len(recs))
	for _, r := range recs {
		rr := r.RR()
		p.appended = append(p.appended, rr)
		p.active[zone+"|"+rr.Name+"|"+rr.Data] = rr
		out = append(out, r)
	}
	return out, nil
}

func (p *memoryDNSProvider) DeleteRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]libdns.Record, 0, len(recs))
	for _, r := range recs {
		rr := r.RR()
		p.deleted = append(p.deleted, rr)
		delete(p.active, zone+"|"+rr.Name+"|"+rr.Data)
		out = append(out, r)
	}
	return out, nil
}

type fakeACMEServer struct {
	server    *httptest.Server
	caCert    *x509.Certificate
	caKey     *ecdsa.PrivateKey
	roots     *x509.CertPool
	mu        sync.Mutex
	nextOrder int64
	orders    map[string]*fakeACMEOrder
	issued    atomic.Int64
}

type fakeACMEOrder struct {
	id          string
	identifiers []acmeIdentifier
	validated   map[string]bool
	certPEM     []byte
}

type acmeIdentifier struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

func newFakeACMEServer(t *testing.T) *fakeACMEServer {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Mesh Test ACME CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeACMEServer{
		caCert: caCert,
		caKey:  caKey,
		orders: map[string]*fakeACMEOrder{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/dir", f.handleDirectory)
	mux.HandleFunc("/nonce", f.handleNonce)
	mux.HandleFunc("/acct", f.handleAccount)
	mux.HandleFunc("/order", f.handleNewOrder)
	mux.HandleFunc("/order/", f.handleOrder)
	mux.HandleFunc("/authz/", f.handleAuthz)
	mux.HandleFunc("/chall/", f.handleChallenge)
	mux.HandleFunc("/finalize/", f.handleFinalize)
	mux.HandleFunc("/cert/", f.handleCert)
	f.server = httptest.NewTLSServer(mux)
	t.Cleanup(f.server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(f.server.Certificate())
	roots.AddCert(caCert)
	f.roots = roots
	return f
}

func (f *fakeACMEServer) writeNonce(w http.ResponseWriter) {
	w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", time.Now().UnixNano()))
}

func decodeJWSPayload(r *http.Request, dst any) error {
	var jws struct {
		Payload string `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&jws); err != nil {
		return fmt.Errorf("decode jws envelope: %w", err)
	}
	if jws.Payload == "" || dst == nil {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(jws.Payload)
	if err != nil {
		return fmt.Errorf("decode jws base64 payload: %w", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("decode jws json payload: %w", err)
	}
	return nil
}

func (f *fakeACMEServer) handleDirectory(w http.ResponseWriter, _ *http.Request) {
	f.writeNonce(w)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"newNonce":   f.server.URL + "/nonce",
		"newAccount": f.server.URL + "/acct",
		"newOrder":   f.server.URL + "/order",
	})
}

func (f *fakeACMEServer) handleNonce(w http.ResponseWriter, _ *http.Request) {
	f.writeNonce(w)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeACMEServer) handleAccount(w http.ResponseWriter, _ *http.Request) {
	f.writeNonce(w)
	w.Header().Set("Location", f.server.URL+"/acct/1")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "valid"})
}

func (f *fakeACMEServer) handleNewOrder(w http.ResponseWriter, r *http.Request) {
	f.writeNonce(w)
	var req struct {
		Identifiers []acmeIdentifier `json:"identifiers"`
	}
	if err := decodeJWSPayload(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.nextOrder++
	id := fmt.Sprintf("%d", f.nextOrder)
	order := &fakeACMEOrder{id: id, identifiers: req.Identifiers, validated: map[string]bool{}}
	f.orders[id] = order
	f.mu.Unlock()

	authzs := make([]string, len(req.Identifiers))
	for i := range req.Identifiers {
		authzs[i] = fmt.Sprintf("%s/authz/%s-%d", f.server.URL, id, i)
	}
	w.Header().Set("Location", f.server.URL+"/order/"+id)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":         "pending",
		"identifiers":    req.Identifiers,
		"authorizations": authzs,
		"finalize":       f.server.URL + "/finalize/" + id,
	})
}

func (f *fakeACMEServer) handleOrder(w http.ResponseWriter, r *http.Request) {
	f.writeNonce(w)
	id := strings.TrimPrefix(r.URL.Path, "/order/")
	f.mu.Lock()
	order := f.orders[id]
	f.mu.Unlock()
	if order == nil {
		http.NotFound(w, r)
		return
	}
	status := "ready"
	var certURL string
	if len(order.certPEM) > 0 {
		status = "valid"
		certURL = f.server.URL + "/cert/" + id
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":      status,
		"identifiers": order.identifiers,
		"finalize":    f.server.URL + "/finalize/" + id,
		"certificate": certURL,
	})
}

func (f *fakeACMEServer) handleAuthz(w http.ResponseWriter, r *http.Request) {
	f.writeNonce(w)
	rest := strings.TrimPrefix(r.URL.Path, "/authz/")
	id, idxStr, _ := strings.Cut(rest, "-")
	f.mu.Lock()
	order := f.orders[id]
	valid := order != nil && order.validated[rest]
	f.mu.Unlock()
	if order == nil {
		http.NotFound(w, r)
		return
	}
	ident := order.identifiers[0]
	if idxStr != "" && idxStr != "0" && len(order.identifiers) > 1 {
		ident = order.identifiers[1]
	}
	wildcard := strings.HasPrefix(ident.Value, "*.")
	if wildcard {
		ident.Value = strings.TrimPrefix(ident.Value, "*.")
	}
	status := "pending"
	if valid {
		status = "valid"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":     status,
		"identifier": ident,
		"wildcard":   wildcard,
		"challenges": []map[string]any{
			{
				"type":   "dns-01",
				"status": status,
				"url":    f.server.URL + "/chall/" + rest,
				"token":  "token-" + rest,
			},
		},
	})
}

func (f *fakeACMEServer) handleChallenge(w http.ResponseWriter, r *http.Request) {
	f.writeNonce(w)
	rest := strings.TrimPrefix(r.URL.Path, "/chall/")
	id, _, _ := strings.Cut(rest, "-")
	f.mu.Lock()
	if order := f.orders[id]; order != nil {
		order.validated[rest] = true
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":   "dns-01",
		"status": "valid",
		"url":    f.server.URL + "/chall/" + rest,
		"token":  "token-" + rest,
	})
}

func (f *fakeACMEServer) handleFinalize(w http.ResponseWriter, r *http.Request) {
	f.writeNonce(w)
	id := strings.TrimPrefix(r.URL.Path, "/finalize/")
	var req struct {
		CSR string `json:"csr"`
	}
	if err := decodeJWSPayload(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	csrDER, err := base64.RawURLEncoding.DecodeString(req.CSR)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	serial := f.issued.Add(1) + 100
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      csr.Subject,
		DNSNames:     csr.DNSNames,
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(48 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, tpl, f.caCert, csr.PublicKey, f.caKey)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var pemBuf strings.Builder
	_ = pem.Encode(&pemBuf, &pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	_ = pem.Encode(&pemBuf, &pem.Block{Type: "CERTIFICATE", Bytes: f.caCert.Raw})

	f.mu.Lock()
	order := f.orders[id]
	order.certPEM = []byte(pemBuf.String())
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":      "valid",
		"identifiers": order.identifiers,
		"certificate": f.server.URL + "/cert/" + id,
	})
}

func (f *fakeACMEServer) handleCert(w http.ResponseWriter, r *http.Request) {
	f.writeNonce(w)
	id := strings.TrimPrefix(r.URL.Path, "/cert/")
	f.mu.Lock()
	order := f.orders[id]
	f.mu.Unlock()
	if order == nil || len(order.certPEM) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/pem-certificate-chain")
	_, _ = w.Write(order.certPEM)
}

func TestChallengeOnlyProviderRejectsNonChallengeMutations(t *testing.T) {
	mem := newMemoryDNSProvider()
	provider, err := newChallengeOnlyProvider(map[string]ChallengeDNSProvider{
		"shaulavo.dev": mem,
		"sprockt.dev":  mem,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Refuse A record (would touch private DNS or Brine).
	if _, err := provider.AppendRecords(ctx, "shaulavo.dev.", []libdns.Record{
		libdns.Address{Name: "app", IP: netip.MustParseAddr("100.64.0.1")},
	}); err == nil {
		t.Fatal("non-TXT A record was accepted")
	}
	// Refuse non-challenge TXT record.
	if _, err := provider.AppendRecords(ctx, "sprockt.dev.", []libdns.Record{
		libdns.TXT{Name: "fregat", Text: "not-a-challenge"},
	}); err == nil {
		t.Fatal("non-challenge TXT record was accepted")
	}
	// Refuse unknown zone.
	if _, err := provider.AppendRecords(ctx, "other.example.", []libdns.Record{
		libdns.TXT{Name: "_acme-challenge", Text: "ok"},
	}); err == nil {
		t.Fatal("unconfigured zone was accepted")
	}
	// Accept valid _acme-challenge TXT record and cleanup.
	rec := libdns.TXT{Name: "_acme-challenge.fregat", Text: "challenge-token"}
	if _, err := provider.AppendRecords(ctx, "sprockt.dev.", []libdns.Record{rec}); err != nil {
		t.Fatalf("valid challenge append failed: %v", err)
	}
	if _, err := provider.DeleteRecords(ctx, "sprockt.dev.", []libdns.Record{rec}); err != nil {
		t.Fatalf("valid challenge delete failed: %v", err)
	}
}

func TestReadTokenFileRequiresPrivateMode(t *testing.T) {
	dir := t.TempDir()
	insecure := filepath.Join(dir, "insecure.token")
	if err := os.WriteFile(insecure, []byte("secret-token\n"), 0o644); err != nil { //nolint:gosec // intentionally world-readable fixture to verify rejection
		t.Fatal(err)
	}
	if _, err := ReadTokenFile(insecure); err == nil {
		t.Fatal("world-readable token file was accepted")
	}
	secure := filepath.Join(dir, "secure.token")
	if err := os.WriteFile(secure, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := ReadTokenFile(secure)
	if err != nil || token != "secret-token" {
		t.Fatalf("ReadTokenFile = %q, %v", token, err)
	}
}

func TestCertMagicIssuanceRotationAndUnknownSNI(t *testing.T) {
	acmeSrv := newFakeACMEServer(t)
	shaulDNS := newMemoryDNSProvider()
	sprocktDNS := newMemoryDNSProvider()
	stateDir := t.TempDir()

	tokA := filepath.Join(stateDir, "cf-shaulavo.token")
	tokB := filepath.Join(stateDir, "cf-sprockt.token")
	if err := os.WriteFile(tokA, []byte("tok-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokB, []byte("tok-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Environment: EnvironmentLive,
		Email:       "ops@shaulavo.dev",
		AcceptTerms: true,
		SANs:        []string{"*.shaulavo.dev", "fregat.sprockt.dev"},
		Zones: []ZoneConfig{
			{Domain: "shaulavo.dev", TokenFile: tokA},
			{Domain: "sprockt.dev", TokenFile: tokB},
		},
	}
	mgr, err := NewManager(ManagerOptions{
		StateDir:           stateDir,
		Config:             cfg,
		CAURL:              acmeSrv.server.URL + "/dir",
		TrustedRoots:       acmeSrv.roots,
		DNSProviders:       map[string]ChallengeDNSProvider{"shaulavo.dev": shaulDNS, "sprockt.dev": sprocktDNS},
		PropagationTimeout: -1, // skip public DNS wait in isolated mock test
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := mgr.magic.ManageSync(ctx, mgr.sans); err != nil {
		t.Fatalf("ManageSync: %v", err)
	}
	if len(shaulDNS.appended) == 0 || len(sprocktDNS.appended) == 0 {
		t.Fatalf("expected DNS-01 TXT challenges on both zones: shaul=%d sprockt=%d", len(shaulDNS.appended), len(sprocktDNS.appended))
	}
	if len(shaulDNS.active) != 0 || len(sprocktDNS.active) != 0 {
		t.Fatalf("DNS-01 challenge TXT records were not cleaned up")
	}

	// Verify both approved custom domains return valid certs.
	certA1, err := mgr.GetCertificate(&tls.ClientHelloInfo{ServerName: "7k3d.shaulavo.dev"})
	if err != nil || certA1 == nil {
		t.Fatalf("GetCertificate(*.shaulavo.dev): %v", err)
	}
	certB1, err := mgr.GetCertificate(&tls.ClientHelloInfo{ServerName: "fregat.sprockt.dev"})
	if err != nil || certB1 == nil {
		t.Fatalf("GetCertificate(fregat.sprockt.dev): %v", err)
	}
	leafA1, err := x509.ParseCertificate(certA1.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}

	// Unknown SNI is rejected without triggering issuance.
	issuedBefore := acmeSrv.issued.Load()
	for _, bad := range []string{"", "unknown.example.com", "other.sprockt.dev", "deep.sub.shaulavo.dev"} {
		if _, err := mgr.GetCertificate(&tls.ClientHelloInfo{ServerName: bad}); !errors.Is(err, ErrUnknownSNI) {
			t.Fatalf("GetCertificate(%q) = %v, want ErrUnknownSNI", bad, err)
		}
	}
	if acmeSrv.issued.Load() != issuedBefore {
		t.Fatalf("unknown SNI triggered ACME issuance")
	}

	// Live TLS rotation replaces the served leaf serial without recreating the listener.
	for _, san := range mgr.sans {
		existing := mgr.cache.AllMatchingCertificates(san)
		if err := mgr.magic.RenewCertSync(ctx, san, true); err != nil {
			t.Fatalf("RenewCertSync(%s): %v", san, err)
		}
		fresh, err := mgr.magic.CacheManagedCertificate(ctx, san)
		if err != nil {
			t.Fatalf("CacheManagedCertificate(%s): %v", san, err)
		}
		var obsolete []string
		for _, old := range existing {
			if old.Hash() != fresh.Hash() {
				obsolete = append(obsolete, old.Hash())
			}
		}
		if len(obsolete) > 0 {
			mgr.cache.Remove(obsolete)
		}
	}
	certA2, err := mgr.GetCertificate(&tls.ClientHelloInfo{ServerName: "7k3d.shaulavo.dev"})
	if err != nil {
		t.Fatalf("GetCertificate after rotation: %v", err)
	}
	leafA2, err := x509.ParseCertificate(certA2.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if leafA1.SerialNumber.Cmp(leafA2.SerialNumber) == 0 {
		t.Fatalf("certificate serial did not rotate: %v", leafA2.SerialNumber)
	}

	// Distinct live vs staging state directories.
	stagingCfg := cfg
	stagingCfg.Environment = EnvironmentStaging
	stagingMgr, err := NewManager(ManagerOptions{
		StateDir:           stateDir,
		Config:             stagingCfg,
		CAURL:              acmeSrv.server.URL + "/dir",
		TrustedRoots:       acmeSrv.roots,
		DNSProviders:       map[string]ChallengeDNSProvider{"shaulavo.dev": shaulDNS, "sprockt.dev": sprocktDNS},
		PropagationTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stagingMgr.Close)
	if stagingMgr.storageDir == mgr.storageDir {
		t.Fatalf("staging and live share storage dir %s", mgr.storageDir)
	}
	stagingMgr.MarkIngressReady()
	if len(stagingMgr.PrivateNames()) != 0 {
		t.Fatalf("staging advertised live private names")
	}
}

func TestColdStartReadinessAndWildcardCoverage(t *testing.T) {
	stateDir := t.TempDir()
	tok := filepath.Join(stateDir, "cf.token")
	if err := os.WriteFile(tok, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var cachePEM func(context.Context, []byte, []byte) (string, error)
	mgr, err := NewManager(ManagerOptions{
		StateDir: stateDir,
		Config: Config{
			Environment: EnvironmentLive,
			Email:       "ops@shaulavo.dev",
			AcceptTerms: true,
			SANs:        []string{"*.shaulavo.dev"},
			Zones:       []ZoneConfig{{Domain: "shaulavo.dev", TokenFile: tok}},
		},
		OnCache: func(fn func(context.Context, []byte, []byte) (string, error)) { cachePEM = fn },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)

	now := time.Now().UTC()
	// Cold start with an empty cache must never panic and must report not ready.
	if mgr.HostCertificateValid("7k3d.shaulavo.dev", now) {
		t.Fatal("empty cache reported HostCertificateValid=true")
	}
	if mgr.SANCovered("*.shaulavo.dev", now) {
		t.Fatal("empty cache reported SANCovered=true")
	}
	if err := mgr.LiveCertificatesReady(now); err == nil {
		t.Fatal("empty cache reported LiveCertificatesReady=nil")
	}
	if err := mgr.AppDomainsReady([]string{"shaulavo.dev"}, now); err == nil {
		t.Fatal("empty cache reported AppDomainsReady=nil")
	}

	// An exact leaf for mesh-probe.shaulavo.dev must NOT satisfy *.shaulavo.dev.
	exactCert, exactKey := selfSignedTestCertPEM(t, now, "mesh-probe.shaulavo.dev")
	if _, err := cachePEM(context.Background(), exactCert, exactKey); err != nil {
		t.Fatal(err)
	}
	if mgr.SANCovered("*.shaulavo.dev", now) {
		t.Fatal("exact mesh-probe cert satisfied wildcard SAN *.shaulavo.dev")
	}
	if err := mgr.LiveCertificatesReady(now); err == nil {
		t.Fatal("exact mesh-probe cert satisfied LiveCertificatesReady for *.shaulavo.dev")
	}
	mgr.MarkIngressReady()
	if err := mgr.AppDomainsReady([]string{"shaulavo.dev"}, now); err == nil {
		t.Fatal("exact mesh-probe cert satisfied AppDomainsReady for *.shaulavo.dev")
	}

	// Caching a real *.shaulavo.dev wildcard cert satisfies both checks.
	wildCert, wildKey := selfSignedTestCertPEM(t, now, "*.shaulavo.dev")
	if _, err := cachePEM(context.Background(), wildCert, wildKey); err != nil {
		t.Fatal(err)
	}
	if !mgr.SANCovered("*.shaulavo.dev", now) {
		t.Fatal("wildcard cert did not satisfy SANCovered")
	}
	if err := mgr.LiveCertificatesReady(now); err != nil {
		t.Fatalf("LiveCertificatesReady with wildcard cert failed: %v", err)
	}
	if err := mgr.AppDomainsReady([]string{"shaulavo.dev"}, now); err != nil {
		t.Fatalf("AppDomainsReady with wildcard cert failed: %v", err)
	}

	// An expired exact leaf shadowing the wildcard must fail readiness just as
	// CertMagic's handshake selection serves the expired exact leaf.
	expMgr, err := NewManager(ManagerOptions{
		StateDir: t.TempDir(),
		Config: Config{
			Environment: EnvironmentLive,
			Email:       "ops@shaulavo.dev",
			AcceptTerms: true,
			SANs:        []string{"*.shaulavo.dev", "pc.shaulavo.dev"},
			Zones:       []ZoneConfig{{Domain: "shaulavo.dev", TokenFile: tok}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(expMgr.Close)
	if _, err := expMgr.magic.CacheUnmanagedCertificatePEMBytes(context.Background(), wildCert, wildKey, nil); err != nil {
		t.Fatal(err)
	}
	expiredCert, expiredKey := selfSignedTestCertPEMWindow(t, now.Add(-48*time.Hour), now.Add(-time.Hour), "pc.shaulavo.dev")
	if _, err := expMgr.magic.CacheUnmanagedCertificatePEMBytes(context.Background(), expiredCert, expiredKey, nil); err != nil {
		t.Fatal(err)
	}
	if expMgr.HostCertificateValid("pc.shaulavo.dev", now) {
		t.Fatal("HostCertificateValid returned true despite expired exact leaf shadowing wildcard")
	}
	if expMgr.SANCovered("pc.shaulavo.dev", now) {
		t.Fatal("SANCovered returned true despite expired exact leaf shadowing wildcard")
	}
	if err := expMgr.LiveCertificatesReady(now); err == nil {
		t.Fatal("LiveCertificatesReady returned nil despite expired exact leaf shadowing wildcard")
	}
}

func selfSignedTestCertPEM(t *testing.T, now time.Time, dnsNames ...string) ([]byte, []byte) {
	t.Helper()
	return selfSignedTestCertPEMWindow(t, now.Add(-time.Minute), now.Add(24*time.Hour), dnsNames...)
}

func selfSignedTestCertPEMWindow(t *testing.T, notBefore, notAfter time.Time, dnsNames ...string) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		DNSNames:     dnsNames,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}
