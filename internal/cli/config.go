package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/shaul/mesh/internal/fleetshare"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/machinename"
	"github.com/shaul/mesh/internal/session"
)

const (
	hostConfigVersion      = 1
	hostConfigName         = "hosts.json"
	maximumConfiguredHosts = 256
)

// HostRecord is the local address book entry for one adopted Mesh host.
type HostRecord struct {
	MachineName   string `json:"-"`
	NameRevision  uint64 `json:"-"`
	NameVerified  bool   `json:"-"`
	NameConflict  bool   `json:"-"`
	NamePriority  bool   `json:"-"`
	NameSuffix    string `json:"-"`
	local         bool
	targetName    string
	ID            string   `json:"id"`
	MeshIdentity  string   `json:"meshIdentity"`
	TailscaleName string   `json:"tailscaleName,omitempty"`
	Addresses     []string `json:"addresses,omitempty"`
	Endpoint      string   `json:"endpoint"`
}

type hostConfig struct {
	Version        int                `json:"version"`
	Hosts          []HostRecord       `json:"hosts"`
	Dashboard      *DashboardSettings `json:"dashboard,omitempty"`
	UsageCollector string             `json:"usageCollector,omitempty"`
}

// ConfigPath returns the host address book path. MESH_CONFIG_DIR overrides the
// platform location so tests and portable installations can isolate it.
func ConfigPath() (string, error) {
	dir := os.Getenv("MESH_CONFIG_DIR")
	if dir == "" {
		dir = os.Getenv("XDG_CONFIG_HOME")
		if dir != "" {
			dir = filepath.Join(dir, "mesh")
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", fmt.Errorf("locate home directory: %w", err)
			}
			dir = filepath.Join(home, ".config", "mesh")
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve Mesh config directory %s: %w", dir, err)
	}
	return filepath.Join(abs, hostConfigName), nil
}

// TailscaleAuthKeyPath is where mesh looks for an auth key when none is named.
// It sits beside hosts.json, which every mesh add already prints, rather than
// as a loose dotfile in the home directory.
func TailscaleAuthKeyPath() (string, error) {
	config, err := ConfigPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(config), "tailscale-auth-key"), nil
}

// LoadHosts reads and validates the local host address book.
func LoadHosts() ([]HostRecord, error) {
	config, err := loadHostConfig()
	if err != nil {
		return nil, err
	}
	path, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	shared, err := fleetshare.Hosts(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("load shared connections: %w", err)
	}
	config.Hosts, err = withSharedConnections(config.Hosts, shared)
	if err != nil {
		return nil, err
	}
	owners := make([]string, 0, len(config.Hosts))
	for _, host := range config.Hosts {
		if _, err := identity.IdentityKey(host.ID); err != nil {
			continue
		}
		owners = append(owners, host.ID)
	}
	claims, err := machinename.CachedClaims(filepath.Dir(path), owners)
	if err != nil {
		return nil, fmt.Errorf("load cached machine name: %w", err)
	}
	for i := range config.Hosts {
		host := &config.Hosts[i]
		claim := claims[host.ID]
		host.MachineName, host.NameRevision = claim.MachineName, claim.Revision
	}
	ProjectHostNames(config.Hosts)
	sortHosts(config.Hosts)
	return config.Hosts, nil
}

func loadHostConfig() (hostConfig, error) {
	path, err := ConfigPath()
	if err != nil {
		return hostConfig{}, err
	}
	contents, err := os.ReadFile(path) //nolint:gosec // path is Mesh's fixed per-user host configuration file
	if errors.Is(err, os.ErrNotExist) {
		return hostConfig{Version: hostConfigVersion}, nil
	}
	if err != nil {
		return hostConfig{}, fmt.Errorf("read host config %s: %w", path, err)
	}
	return parseHostConfig(contents, path)
}

func parseHostConfig(contents []byte, path string) (hostConfig, error) {
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	var config hostConfig
	if err := decoder.Decode(&config); err != nil {
		return hostConfig{}, fmt.Errorf("parse host config %s: %w; remove the unrecognized field from this file and retry", path, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return hostConfig{}, fmt.Errorf("parse host config %s: trailing data: %w", path, err)
	}
	return validateHostConfig(config, path)
}

func validateHostConfig(config hostConfig, path string) (hostConfig, error) {
	if config.Version != hostConfigVersion {
		return hostConfig{}, fmt.Errorf("parse host config %s: version %d is unsupported", path, config.Version)
	}
	if len(config.Hosts) > maximumConfiguredHosts {
		return hostConfig{}, fmt.Errorf("parse host config %s: host count %d exceeds %d", path, len(config.Hosts), maximumConfiguredHosts)
	}
	identities := make(map[string]bool, len(config.Hosts))
	for i, record := range config.Hosts {
		host, err := validateHostRecord(record)
		if err != nil {
			return hostConfig{}, fmt.Errorf("parse host config %s: host %d: %w", path, i+1, err)
		}
		if identities[host.ID] {
			return hostConfig{}, fmt.Errorf("parse host config %s: duplicate host ID %q", path, host.ID)
		}
		identities[host.ID] = true
		config.Hosts[i] = host
	}
	if config.UsageCollector != "" {
		if _, err := identity.IdentityKey(config.UsageCollector); err != nil {
			return hostConfig{}, fmt.Errorf("usageCollector in %s needs an exact Mesh identity: %w", path, err)
		}
	}
	sortHosts(config.Hosts)
	return config, nil
}

// SaveHost atomically adds or replaces one adopted host in the address book.
func SaveHost(record HostRecord) error {
	host, err := validateHostRecord(record)
	if err != nil {
		return err
	}
	return withClientConfigLock(context.Background(), true, func(dir *os.File, path string) error {
		config, err := readLockedHostConfig(dir, path)
		if err != nil {
			return err
		}
		replaced := false
		for i, existing := range config.Hosts {
			if existing.ID == host.ID {
				config.Hosts[i], replaced = host, true
			}
		}
		if !replaced {
			config.Hosts = append(config.Hosts, host)
		}
		sortHosts(config.Hosts)
		return writeLockedHostConfig(dir, config)
	})
}

func validateHostRecord(record HostRecord) (HostRecord, error) {
	record.ID = strings.TrimSpace(record.ID)
	record.MeshIdentity = strings.TrimSpace(record.MeshIdentity)
	record.TailscaleName = strings.TrimSpace(record.TailscaleName)
	record.Endpoint = strings.TrimSpace(record.Endpoint)
	if record.ID == "" {
		return HostRecord{}, fmt.Errorf("host %q has no stable ID", record.ID)
	}
	if record.MeshIdentity == "" {
		return HostRecord{}, fmt.Errorf("host %q has no Mesh identity", record.ID)
	}
	endpoint, err := url.Parse(record.Endpoint)
	if err != nil || (endpoint.Scheme != "ws" && endpoint.Scheme != "wss") || endpoint.Host == "" || endpoint.Path == "" || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return HostRecord{}, fmt.Errorf("host %q has invalid WebSocket endpoint %q", record.ID, record.Endpoint)
	}
	record.Addresses = append([]string(nil), record.Addresses...)
	for i := range record.Addresses {
		record.Addresses[i] = strings.TrimSpace(record.Addresses[i])
		if _, err := netip.ParseAddr(record.Addresses[i]); err != nil {
			return HostRecord{}, fmt.Errorf("host %q has invalid Tailscale address %q: %w", record.ID, record.Addresses[i], err)
		}
	}
	return record, nil
}

func writeLockedHostConfig(dir *os.File, config hostConfig) error {
	if len(config.Hosts) > maximumConfiguredHosts {
		return fmt.Errorf("host count %d exceeds %d", len(config.Hosts), maximumConfiguredHosts)
	}
	contents, err := marshalConfigJSON(config, clientConfigLimit)
	if err != nil {
		return fmt.Errorf("encode host config: %w", err)
	}
	return publishClientConfig(dir, contents, syncClientConfig)
}

func marshalConfigJSON(value any, limit int) ([]byte, error) {
	compact, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("marshal JSON: %w", err)
	}
	if len(compact) >= limit {
		return nil, fmt.Errorf("JSON with trailing newline exceeds %d bytes", limit)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		return nil, fmt.Errorf("indent JSON: %w", err)
	}
	if pretty.Len() < limit {
		return append(pretty.Bytes(), '\n'), nil
	}
	return append(compact, '\n'), nil
}

func sortHosts(hosts []HostRecord) {
	sort.Slice(hosts, func(i, j int) bool {
		if hosts[i].MachineName != hosts[j].MachineName {
			return hosts[i].MachineName < hosts[j].MachineName
		}
		return hosts[i].ID < hosts[j].ID
	})
}

// ArgumentTarget is either a machine name or exact host ID or a syntactically valid session ID.
type ArgumentTarget struct {
	Host      *HostRecord
	SessionID string
}

// ResolveArgument classifies the root command's positional argument.
func ResolveArgument(value string, hosts []HostRecord) (ArgumentTarget, error) {
	for _, host := range hosts {
		if value != "" && value == host.ID {
			return ArgumentTarget{Host: &host}, nil
		}
	}
	if target, matched, err := resolveDeclaredArgument(value, hosts); matched || err != nil {
		return target, err
	}
	id, err := session.ParseID(value)
	if err == nil {
		return ArgumentTarget{SessionID: id}, nil
	}
	return ArgumentTarget{}, fmt.Errorf("%q is neither a declared machine name, exact host ID nor a session ID", value)
}

func readLockedHostConfig(dir *os.File, path string) (hostConfig, error) {
	contents, err := readClientConfig(dir)
	if errors.Is(err, os.ErrNotExist) {
		return hostConfig{Version: hostConfigVersion}, nil
	}
	if err != nil {
		return hostConfig{}, err
	}
	return parseHostConfig(contents, path)
}
