package privatetls

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/shaul/mesh/internal/domainpolicy"
	"go.uber.org/zap"
)

const (
	privateTLSDirName = "private-tls"
)

// ErrUnknownSNI reports a TLS handshake for a hostname outside the explicit SAN set.
var ErrUnknownSNI = errors.New("privatetls: SNI is not in the configured SAN set")

// ManagerOptions configures a CertMagic-backed private TLS certificate manager.
type ManagerOptions struct {
	StateDir           string
	Config             Config
	Now                func() time.Time
	CAURL              string
	TrustedRoots       *x509.CertPool
	DNSProviders       map[string]ChallengeDNSProvider
	PropagationTimeout time.Duration
	Resolvers          []string
	Logger             *zap.Logger
	// OnCache, when set, receives a callback for tests and integration fixtures
	// to load or rotate unmanaged PEM certificates into the CertMagic cache.
	OnCache func(func(ctx context.Context, certPEM, keyPEM []byte) (string, error))
}

// Manager owns private local CertMagic storage, DNS-01 issuance, and strict SNI
// certificate selection for one Mesh daemon.
type Manager struct {
	cfg          Config
	storageDir   string
	sans         []string
	privateNames []string
	now          func() time.Time
	cache        *certmagic.Cache
	magic        *certmagic.Config
	ingressReady atomic.Bool
	closeOnce    sync.Once
}

// NewManager initializes isolated CertMagic storage and DNS-01 ACME issuance
// for cfg.SANs without enabling on-demand issuance.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if strings.TrimSpace(opts.StateDir) == "" {
		return nil, errors.New("privatetls: state directory is empty")
	}
	cfg := opts.Config
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	stateDir, err := filepath.Abs(opts.StateDir)
	if err != nil {
		return nil, fmt.Errorf("privatetls: resolve state directory: %w", err)
	}
	storageDir := filepath.Join(stateDir, privateTLSDirName, string(cfg.Environment))
	if err := os.MkdirAll(storageDir, 0o700); err != nil {
		return nil, fmt.Errorf("privatetls: create storage directory: %w", err)
	}
	if err := os.Chmod(storageDir, 0o700); err != nil { //nolint:gosec // owner-only directory permission for private TLS material
		return nil, fmt.Errorf("privatetls: secure storage directory: %w", err)
	}
	provider, err := buildChallengeProvider(cfg.Zones, opts.DNSProviders)
	if err != nil {
		return nil, err
	}
	caURL := resolveCAURL(cfg.Environment, opts.CAURL)
	m := &Manager{
		cfg:          cfg,
		storageDir:   storageDir,
		sans:         slices.Clone(cfg.SANs),
		privateNames: cfg.EffectivePrivateNames(),
		now:          now,
	}
	var magicCfg *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) {
			return magicCfg, nil
		},
		Logger: logger,
	})
	storage := &certmagic.FileStorage{Path: storageDir}
	magicCfg = certmagic.New(cache, certmagic.Config{
		Storage:  storage,
		OnDemand: nil,
		Logger:   logger,
	})
	issuer := certmagic.NewACMEIssuer(magicCfg, certmagic.ACMEIssuer{
		CA:                      caURL,
		Email:                   cfg.Email,
		Agreed:                  cfg.AcceptTerms,
		DisableHTTPChallenge:    true,
		DisableTLSALPNChallenge: true,
		DNS01Solver: &certmagic.DNS01Solver{
			DNSManager: certmagic.DNSManager{
				DNSProvider:        provider,
				PropagationTimeout: opts.PropagationTimeout,
				Resolvers:          slices.Clone(opts.Resolvers),
				Logger:             logger,
			},
		},
		TrustedRoots: opts.TrustedRoots,
		Logger:       logger,
	})
	magicCfg.Issuers = []certmagic.Issuer{issuer}
	m.cache = cache
	m.magic = magicCfg
	if opts.OnCache != nil {
		opts.OnCache(m.cacheCertificatePEM)
	}
	return m, nil
}

func buildChallengeProvider(zones []ZoneConfig, overrides map[string]ChallengeDNSProvider) (*challengeOnlyProvider, error) {
	if len(overrides) > 0 {
		return newChallengeOnlyProvider(overrides)
	}
	return newCloudflareChallengeProvider(zones)
}

func resolveCAURL(env Environment, override string) string {
	if override != "" {
		return override
	}
	if env == EnvironmentStaging {
		return certmagic.LetsEncryptStagingCA
	}
	return certmagic.LetsEncryptProductionCA
}

// ManageAsync starts non-blocking certificate management for the explicit SAN set.
func (m *Manager) ManageAsync(ctx context.Context) error {
	if err := m.magic.ManageAsync(ctx, m.sans); err != nil {
		return fmt.Errorf("privatetls: start certificate management: %w", err)
	}
	return nil
}

func (m *Manager) cacheCertificatePEM(ctx context.Context, certPEM, keyPEM []byte) (string, error) {
	var existing []string
	for _, san := range m.sans {
		for _, cert := range m.cache.AllMatchingCertificates(san) {
			existing = append(existing, cert.Hash())
		}
	}
	hash, err := m.magic.CacheUnmanagedCertificatePEMBytes(ctx, certPEM, keyPEM, nil)
	if err != nil {
		return "", fmt.Errorf("privatetls: cache certificate PEM: %w", err)
	}
	var obsolete []string
	for _, old := range existing {
		if old != hash {
			obsolete = append(obsolete, old)
		}
	}
	if len(obsolete) > 0 {
		m.cache.Remove(obsolete)
	}
	return hash, nil
}

// TLSConfig returns the TLS configuration for the single private HTTPS listener.
// Every connection runs a full handshake. A resumed session skips GetCertificate,
// so its SNI goes unchecked, and crypto/tls no longer reports which certificate
// the client accepted.
func (m *Manager) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS12,
		GetCertificate:         m.GetCertificate,
		SessionTicketsDisabled: true,
	}
}

// ProbeName returns one configured authority for the local HTTPS handshake.
func (m *Manager) ProbeName() string {
	if m == nil || len(m.sans) == 0 {
		return ""
	}
	name, wildcard := strings.CutPrefix(m.sans[0], "*.")
	if wildcard {
		return "mesh-ready." + name
	}
	return name
}

// GetCertificate selects a managed certificate strictly for SNIs in the explicit
// SAN set. Unknown SNIs are rejected without triggering certificate issuance.
func (m *Manager) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello == nil {
		return nil, ErrUnknownSNI
	}
	sni := canonicalSNI(hello.ServerName)
	if sni == "" || !MatchesAllowedSAN(sni, m.sans) {
		return nil, ErrUnknownSNI
	}
	normalized := *hello
	normalized.ServerName = sni
	cert, err := m.magic.GetCertificate(&normalized)
	if err != nil {
		return nil, fmt.Errorf("privatetls: select certificate for %s: %w", sni, err)
	}
	return cert, nil
}

// ViewHostReady reports whether host is covered by a currently valid managed certificate.
func (m *Manager) ViewHostReady(host string, now time.Time) bool {
	if m == nil {
		return false
	}
	if _, _, accepted := domainpolicy.Label(host, false); !accepted {
		return false
	}
	return m.HostCertificateValid(host, now)
}

// HostCertificateValid reports whether host currently has a valid cached certificate
// that CertMagic's handshake selection would serve.
func (m *Manager) HostCertificateValid(host string, now time.Time) bool {
	if m == nil || m.cache == nil {
		return false
	}
	sni := canonicalSNI(host)
	if sni == "" || !MatchesAllowedSAN(sni, m.sans) {
		return false
	}
	return m.certReadyForTarget(sni, now)
}

// SANCovered reports whether CertMagic's handshake selection would serve a
// currently valid cached certificate for san. Wildcard authorities ("*.domain")
// require an actual wildcard SAN on the leaf certificate rather than an exact
// subdomain leaf.
func (m *Manager) SANCovered(san string, now time.Time) bool {
	if m == nil || m.cache == nil {
		return false
	}
	target := canonicalSNI(san)
	if target == "" {
		return false
	}
	return m.certReadyForTarget(target, now)
}

func (m *Manager) certReadyForTarget(target string, now time.Time) bool {
	all := m.cache.AllMatchingCertificates(target)
	if len(all) == 0 {
		return false
	}
	// CertMagic selects exact matches ahead of wildcard matches and never falls
	// through to a wildcard when an exact-matching certificate is cached (even
	// if expired). Mirror that tier precedence so readiness matches handshakes.
	var exact []certmagic.Certificate
	for _, cert := range all {
		if certHasExactName(cert, target) {
			exact = append(exact, cert)
		}
	}
	if len(exact) > 0 {
		return anyValidCertForSAN(exact, target, now)
	}
	if strings.HasPrefix(target, "*.") {
		return false
	}
	return anyValidCertForSAN(all, target, now)
}

func certHasExactName(cert certmagic.Certificate, target string) bool {
	names := cert.Names
	if len(names) == 0 {
		leaf := leafCertificate(cert.Certificate)
		if leaf == nil {
			return false
		}
		names = leaf.DNSNames
	}
	for _, name := range names {
		if canonicalSNI(name) == target {
			return true
		}
	}
	return false
}

func anyValidCertForSAN(certs []certmagic.Certificate, target string, now time.Time) bool {
	for _, cert := range certs {
		if validCertMatchesSAN(cert, target, now) {
			return true
		}
	}
	return false
}

func validCertMatchesSAN(cert certmagic.Certificate, san string, now time.Time) bool {
	leaf := leafCertificate(cert.Certificate)
	if leaf == nil || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return false
	}
	target := canonicalSNI(san)
	if strings.HasPrefix(target, "*.") {
		for _, dnsName := range leaf.DNSNames {
			if canonicalSNI(dnsName) == target {
				return true
			}
		}
		return false
	}
	return leaf.VerifyHostname(target) == nil
}

func leafCertificate(cert tls.Certificate) *x509.Certificate {
	if cert.Leaf != nil {
		return cert.Leaf
	}
	if len(cert.Certificate) == 0 {
		return nil
	}
	parsed, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil
	}
	return parsed
}

// LiveCertificatesReady verifies that this manager runs in the live environment
// and holds currently valid certificates covering every configured SAN authority
// and private machine name.
func (m *Manager) LiveCertificatesReady(now time.Time) error {
	if m == nil {
		return errors.New("privatetls: private TLS manager is not configured")
	}
	if m.cfg.Environment != EnvironmentLive {
		return errors.New("privatetls: staging certificates cannot activate live Tailnet forwarding")
	}
	for _, san := range m.sans {
		if !m.SANCovered(san, now) {
			return fmt.Errorf("privatetls: live certificate covering %s is not ready", san)
		}
	}
	for _, name := range m.privateNames {
		if !m.HostCertificateValid(name, now) {
			return fmt.Errorf("privatetls: live certificate covering %s is not ready", name)
		}
	}
	return nil
}

// AppDomainsReady verifies that private HTTPS ingress is verified and valid
// cached wildcard certificates cover every configured app deployment domain.
func (m *Manager) AppDomainsReady(domains []string, now time.Time) error {
	if m == nil {
		return errors.New("privatetls: private TLS manager is not configured")
	}
	if !m.ingressReady.Load() {
		return errors.New("privatetls: private HTTPS ingress is not verified yet")
	}
	if len(domains) == 0 {
		return errors.New("privatetls: no deployment domains configured")
	}
	for _, domain := range domains {
		canonical := canonicalSNI(domain)
		wildcard := "*." + canonical
		if !slices.Contains(m.sans, wildcard) || !m.SANCovered(wildcard, now) {
			return fmt.Errorf("privatetls: wildcard certificate covering %s is not ready", wildcard)
		}
		if !m.HostCertificateValid("apps."+canonical, now) {
			return fmt.Errorf("privatetls: management host certificate for apps.%s is not ready", canonical)
		}
	}
	return nil
}

// WaitLiveCertificatesReady waits until live certificates cover every configured
// authority or ctx expires. Staging managers fail immediately without waiting.
func (m *Manager) WaitLiveCertificatesReady(ctx context.Context) error {
	if m == nil {
		return errors.New("privatetls: private TLS manager is not configured")
	}
	if m.cfg.Environment != EnvironmentLive {
		return errors.New("privatetls: staging certificates cannot activate live Tailnet forwarding")
	}
	err := m.LiveCertificatesReady(m.now().UTC())
	if err == nil {
		return nil
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", err, ctx.Err())
		case <-ticker.C:
			err = m.LiveCertificatesReady(m.now().UTC())
			if err == nil {
				return nil
			}
		}
	}
}

// MarkIngressReady opens publication of PrivateName / PrivateNames after
// Tailscale TCP/443 forwarding is verified.
func (m *Manager) MarkIngressReady() {
	if m != nil {
		m.ingressReady.Store(true)
	}
}

// PrivateName returns the primary live private machine name once ingress and a
// valid live certificate are ready.
func (m *Manager) PrivateName() string {
	names := m.PrivateNames()
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// PrivateNames returns every configured private machine name covered by a valid
// live certificate once ingress is ready. Staging never advertises live names.
func (m *Manager) PrivateNames() []string {
	if m == nil || m.cfg.Environment != EnvironmentLive || !m.ingressReady.Load() {
		return nil
	}
	now := m.now().UTC()
	var ready []string
	for _, name := range m.privateNames {
		if m.HostCertificateValid(name, now) {
			ready = append(ready, name)
		}
	}
	return ready
}

// Close stops CertMagic's cache maintenance goroutine and releases locks.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.closeOnce.Do(func() {
		if m.cache != nil {
			m.cache.Stop()
		}
	})
}

func canonicalSNI(value string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "."))
}

// MatchesAllowedSAN checks whether sni matches an explicit concrete or single-label
// wildcard entry in allowed.
func MatchesAllowedSAN(sni string, allowed []string) bool {
	sni = canonicalSNI(sni)
	if sni == "" {
		return false
	}
	for _, san := range allowed {
		if san == sni {
			return true
		}
		suffix, wildcard := strings.CutPrefix(san, "*.")
		if !wildcard {
			continue
		}
		prefix, ok := strings.CutSuffix(sni, "."+suffix)
		if ok && prefix != "" && !strings.Contains(prefix, ".") {
			return true
		}
	}
	return false
}
