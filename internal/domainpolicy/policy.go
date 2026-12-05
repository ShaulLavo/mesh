// Package domainpolicy holds immutable deployment naming policy.
package domainpolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/shaul/mesh/internal/hostprofile"
)

type Policy struct {
	Primary                 string   `json:"primary"`
	Aliases                 []string `json:"aliases,omitempty"`
	LegacyCertificateDomain string   `json:"legacyCertificateDomain,omitempty"`
}

var active Policy
var initialize sync.Once

func Parse(reader io.Reader) (Policy, error) {
	var policy Policy
	contents, err := io.ReadAll(io.LimitReader(reader, 65537))
	if err != nil {
		return Policy{}, fmt.Errorf("domain policy: read: %w", err)
	}
	if len(contents) > 65536 {
		return Policy{}, errors.New("domain policy: configuration exceeds 64 KiB")
	}
	if err := hostprofile.CheckJSON(json.NewDecoder(bytes.NewReader(contents)), 0, 32); err != nil {
		return Policy{}, fmt.Errorf("domain policy JSON: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		return Policy{}, fmt.Errorf("domain policy: decode: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return Policy{}, errors.New("domain policy: expected one JSON value")
	}
	if err := policy.Validate(); err != nil {
		return Policy{}, err
	}
	return policy, nil
}

func (p Policy) Validate() error {
	if p.Primary == "" {
		return errors.New("domain policy: primary domain is required")
	}
	domains := p.Domains()
	if len(domains) > 8 {
		return errors.New("domain policy: at most eight domains are supported")
	}
	for index, domain := range domains {
		if err := validateDomain(domain); err != nil {
			return err
		}
		if slices.Contains(domains[:index], domain) {
			return errors.New("domain policy: duplicate domain")
		}
		for _, other := range domains[:index] {
			if strings.HasSuffix(domain, "."+other) || strings.HasSuffix(other, "."+domain) {
				return errors.New("domain policy: overlapping parent domains")
			}
		}
	}
	if p.LegacyCertificateDomain != "" && !slices.Contains(domains, p.LegacyCertificateDomain) {
		return errors.New("domain policy: legacy certificate domain must be accepted")
	}
	return nil
}

func validateDomain(domain string) error {
	if len(domain) > 240 || !strings.Contains(domain, ".") || domain != strings.ToLower(domain) {
		return errors.New("domain policy: domain must be a canonical DNS name")
	}
	if _, err := netip.ParseAddr(domain); err == nil {
		return errors.New("domain policy: domain must be a DNS name")
	}
	for _, label := range strings.Split(domain, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("domain policy: invalid DNS label")
		}
		for _, char := range label {
			if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '-' {
				continue
			}
			return errors.New("domain policy: invalid DNS character")
		}
	}
	return nil
}

// Initialize runs before command construction and before any listener starts.
// Missing policy leaves native sessions usable without enabling deployment names.
func Initialize(path string) error {
	policy, present, err := loadPolicyFile(path)
	if err != nil || !present {
		return err
	}
	return installPolicy(policy)
}

// loadPolicyFile is the one reader for the operator's domains.json, so startup,
// publication and settlement accept exactly the same files.
func loadPolicyFile(path string) (Policy, bool, error) {
	fd, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return Policy{}, false, nil
	}
	if err != nil {
		return Policy{}, false, fmt.Errorf("domain policy: open directory: %w", err)
	}
	dir := os.NewFile(uintptr(fd), filepath.Dir(path))
	defer dir.Close() //nolint:errcheck // reading decides the result
	return loadPolicyAt(dir, filepath.Base(path))
}

// loadPolicyAt never blocks: catalog settlement calls it while holding the
// catalog lock, so a FIFO or device in place of the file is rejected, not read.
// Permissions are the operator's choice, as at startup.
func loadPolicyAt(dir *os.File, name string) (Policy, bool, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return Policy{}, false, nil
	}
	if err != nil {
		return Policy{}, false, fmt.Errorf("domain policy: open: %w", err)
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close() //nolint:errcheck // parsing decides the result
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return Policy{}, false, fmt.Errorf("domain policy: inspect: %w", err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return Policy{}, false, errors.New("domain policy: not a regular file")
	}
	policy, err := Parse(file)
	return policy, err == nil, err
}

func installPolicy(policy Policy) error {
	installed := false
	initialize.Do(func() { active = policy; installed = true })
	if !installed {
		return errors.New("domain policy: already initialized")
	}
	return nil
}

func Current() Policy {
	copyPolicy := active
	copyPolicy.Aliases = slices.Clone(active.Aliases)
	return copyPolicy
}

func (p Policy) Domains() []string {
	if p.Primary == "" {
		return nil
	}
	return append([]string{p.Primary}, p.Aliases...)
}
func Primary() string   { return active.Primary }
func Domains() []string { return active.Domains() }
func (p Policy) Label(host string, private bool) (string, string, bool) {
	for _, domain := range p.Domains() {
		suffix := "." + domain
		if private {
			suffix = ".mesh" + suffix
		}
		label, ok := strings.CutSuffix(host, suffix)
		if ok && label != "" && !strings.Contains(label, ".") {
			return label, domain, true
		}
	}
	return "", "", false
}
func Label(host string, private bool) (string, string, bool) { return active.Label(host, private) }
