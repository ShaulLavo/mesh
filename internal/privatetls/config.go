// Package privatetls manages custom-domain private HTTPS certificates using
// CertMagic and DNS-01 challenge-only Cloudflare providers.
package privatetls

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/shaul/mesh/internal/domainpolicy"
)

const (
	maxConfigBytes       = 1 << 20
	maxTokenBytes        = 4 << 10
	maxManagedSANs       = 64
	maxConfiguredZones   = 16
	maxPrivateNameLength = 253
)

// Environment separates ACME accounts, directories, and certificate storage.
type Environment string

const (
	EnvironmentLive    Environment = "live"
	EnvironmentStaging Environment = "staging"
)

// ZoneConfig binds one DNS zone to an owner-installed, mode-0600 Cloudflare token file.
type ZoneConfig struct {
	Domain    string `json:"domain"`
	TokenFile string `json:"tokenFile"`
}

// Config describes the explicit SAN set and DNS-01 zones managed by one daemon.
type Config struct {
	Environment  Environment  `json:"environment"`
	Email        string       `json:"email"`
	AcceptTerms  bool         `json:"acceptTerms"`
	PrivateName  string       `json:"privateName,omitempty"`
	PrivateNames []string     `json:"privateNames,omitempty"`
	SANs         []string     `json:"sans"`
	Zones        []ZoneConfig `json:"zones"`
}

// LoadConfig strictly parses and validates one private TLS configuration file.
func LoadConfig(path string) (Config, error) {
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return Config{}, errors.New("privatetls: config path must be clean and absolute")
	}
	contents, err := readRegularFile(path, maxConfigBytes, false)
	if err != nil {
		return Config{}, fmt.Errorf("privatetls: read config %s: %w", path, err)
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(contents))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("privatetls: parse config %s: %w", path, err)
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("privatetls: config %s contains trailing JSON data", path)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks every field of Config before opening storage or ACME clients.
func (c *Config) Validate() error {
	if c.Environment == "" {
		c.Environment = EnvironmentLive
	}
	if c.Environment != EnvironmentLive && c.Environment != EnvironmentStaging {
		return fmt.Errorf("privatetls: environment %q must be live or staging", c.Environment)
	}
	if strings.TrimSpace(c.Email) == "" || strings.TrimSpace(c.Email) != c.Email || strings.ContainsAny(c.Email, "\r\n") {
		return errors.New("privatetls: ACME email is required")
	}
	if !c.AcceptTerms {
		return errors.New("privatetls: acceptTerms must be true")
	}
	if err := c.validatePrivateNames(); err != nil {
		return err
	}
	if err := c.validateZones(); err != nil {
		return err
	}
	return c.validateSANs()
}

func (c *Config) validatePrivateNames() error {
	if c.PrivateName != "" {
		if err := ValidatePrivateName(c.PrivateName); err != nil {
			return err
		}
	}
	for _, name := range c.PrivateNames {
		if err := ValidatePrivateName(name); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateZones() error {
	if len(c.Zones) == 0 || len(c.Zones) > maxConfiguredZones {
		return fmt.Errorf("privatetls: zone count %d must be between 1 and %d", len(c.Zones), maxConfiguredZones)
	}
	seen := make(map[string]struct{}, len(c.Zones))
	for _, zone := range c.Zones {
		if err := validateCanonicalZone(zone.Domain); err != nil {
			return err
		}
		if _, dup := seen[zone.Domain]; dup {
			return fmt.Errorf("privatetls: duplicate zone %q", zone.Domain)
		}
		seen[zone.Domain] = struct{}{}
		if !filepath.IsAbs(zone.TokenFile) || filepath.Clean(zone.TokenFile) != zone.TokenFile {
			return fmt.Errorf("privatetls: zone %s tokenFile must be a clean absolute path", zone.Domain)
		}
	}
	return nil
}

func (c *Config) validateSANs() error {
	if len(c.SANs) == 0 || len(c.SANs) > maxManagedSANs {
		return fmt.Errorf("privatetls: SAN count %d must be between 1 and %d", len(c.SANs), maxManagedSANs)
	}
	seen := make(map[string]struct{}, len(c.SANs))
	for _, san := range c.SANs {
		if err := ValidateSAN(san); err != nil {
			return err
		}
		if _, dup := seen[san]; dup {
			return fmt.Errorf("privatetls: duplicate SAN %q", san)
		}
		seen[san] = struct{}{}
		if !c.sanCoveredByZone(san) {
			return fmt.Errorf("privatetls: SAN %q has no configured DNS-01 zone", san)
		}
	}
	return nil
}

func (c *Config) sanCoveredByZone(san string) bool {
	target := strings.TrimPrefix(san, "*.")
	for _, zone := range c.Zones {
		if target == zone.Domain || strings.HasSuffix(target, "."+zone.Domain) {
			return true
		}
	}
	return false
}

// EffectivePrivateNames returns the canonical deduplicated machine private names.
func (c Config) EffectivePrivateNames() []string {
	var names []string
	if c.PrivateName != "" {
		names = append(names, c.PrivateName)
	}
	for _, name := range c.PrivateNames {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// ValidateSAN validates one explicit concrete or single-wildcard DNS name.
func ValidateSAN(san string) error {
	if len(san) < 3 || len(san) > maxPrivateNameLength || san != strings.ToLower(san) {
		return fmt.Errorf("privatetls: invalid SAN %q", san)
	}
	base := san
	if strings.HasPrefix(san, "*.") {
		base = strings.TrimPrefix(san, "*.")
	}
	if strings.Contains(base, "*") || !strings.Contains(base, ".") {
		return fmt.Errorf("privatetls: invalid SAN %q", san)
	}
	return validateCanonicalZone(base)
}

func validateCanonicalZone(domain string) error {
	if len(domain) < 3 || len(domain) > maxPrivateNameLength || domain != strings.ToLower(domain) {
		return fmt.Errorf("privatetls: invalid DNS domain %q", domain)
	}
	if strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || !strings.Contains(domain, ".") {
		return fmt.Errorf("privatetls: invalid DNS domain %q", domain)
	}
	for _, label := range strings.Split(domain, ".") {
		if err := validateDNSLabel(label); err != nil {
			return fmt.Errorf("privatetls: invalid DNS domain %q: %w", domain, err)
		}
	}
	return nil
}

func validateDNSLabel(label string) error {
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return fmt.Errorf("invalid DNS label %q", label)
	}
	for _, ch := range label {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			continue
		}
		return fmt.Errorf("invalid DNS label %q", label)
	}
	return nil
}

// ValidatePrivateName accepts a canonical machine host in a configured private namespace.
func ValidatePrivateName(name string) error {
	label, _, accepted := domainpolicy.Label(name, true)
	if !accepted || len(name) > maxPrivateNameLength {
		return errors.New("privatetls: private name is outside configured namespaces")
	}
	return validateDNSLabel(label)
}

// ReadTokenFile loads an owner-installed mode-0600 Cloudflare zone token file.
func ReadTokenFile(path string) (string, error) {
	contents, err := readRegularFile(path, maxTokenBytes, true)
	if err != nil {
		return "", fmt.Errorf("privatetls: read token file %s: %w", path, err)
	}
	token := strings.TrimSuffix(string(contents), "\n")
	if token == "" || strings.ContainsAny(token, "\x00\r\n\t ") {
		return "", fmt.Errorf("privatetls: token file %s contains an empty or invalid token", path)
	}
	return token, nil
}

func readRegularFile(path string, maxBytes int64, requireMode0600 bool) ([]byte, error) {
	file, err := os.Open(path) //nolint:gosec // operator-selected config or token file
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if requireMode0600 && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must not be accessible to group or other users (mode %o)", path, info.Mode().Perm())
	}
	if info.Size() <= 0 || info.Size() > maxBytes {
		return nil, fmt.Errorf("%s size %d is outside 1..%d bytes", path, info.Size(), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, maxBytes)
	}
	return data, nil
}
