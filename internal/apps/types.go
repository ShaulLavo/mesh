// Package apps implements disposable private websites backed by SQLite durable
// rows, shared managed route workers, and owner browser authorization.
package apps

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"time"

	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/transfer"
	"github.com/shaul/mesh/internal/webauth"
)

const managementLabel = "apps"

func Domain() string           { return domainpolicy.Primary() }
func ManagementHost() string   { return managementLabel + "." + Domain() }
func ManagementOrigin() string { return "https://" + ManagementHost() }

const (
	IdleTTL    = 24 * time.Hour
	MaxArchive = 64 << 20
	ChunkSize  = transfer.ChunkSize

	statusActive   = "active"
	statusExpired  = "expired"
	statusDeleted  = "deleted"
	cleanupPending = "pending"
	kindStatic     = "static"
	kindServer     = "server"
	phaseReady     = "ready"
	phasePreparing = "preparing"
	phaseFailed    = "failed"
)

var (
	// ErrCapacity reports transient concurrency saturation.
	ErrCapacity = errors.New("app: concurrency capacity exhausted")
	// ErrUnavailable reports that the app/auth runtime is reloading or closed.
	ErrUnavailable = errors.New("app: service is temporarily unavailable; retry")
	// ErrRequestConflict reports a reused request token with a different payload
	// or a mismatched expected generation.
	ErrRequestConflict = errors.New("app: request conflicts with committed state")
)

var idPattern = regexp.MustCompile(`^[0123456789abcdefghjkmnpqrstvwxyz]{4}$`)

func ValidID(id string) bool {
	return storedID(id) && id != managementLabel && !serve.ReservedLabel(id)
}

func storedID(id string) bool { return idPattern.MatchString(id) }

func URL(id string) string { return "https://" + id + "." + Domain() }

// KeepKind asks the host to reuse the committed recipe on update. An explicit
// value makes hosts that only support full recipes reject this request.
const KeepKind = "keep"

// Request carries one owner app control command over local Unix socket or Mesh SSH.
type Request struct {
	MaxBytes           SizeLimit `json:"maxBytes,omitempty"`
	RequestToken       string    `json:"requestToken,omitempty"`
	ExpectedGeneration uint64    `json:"expectedGeneration,omitempty"`
	Action             string    `json:"action"`
	ID                 string    `json:"id,omitempty"`
	Path               string    `json:"path,omitempty"`
	Kind               string    `json:"kind,omitempty"`
	Command            string    `json:"command,omitempty"`
	Setup              string    `json:"setup,omitempty"`
	Port               int       `json:"port,omitempty"`
	Env                []string  `json:"env,omitempty"`
	UploadID           string    `json:"uploadId,omitempty"`
	Data               []byte    `json:"data,omitempty"`
	Digest             string    `json:"digest,omitempty"`
	Code               string    `json:"code,omitempty"`
	BrowserID          string    `json:"browserId,omitempty"`
	Offset             int64     `json:"offset,omitempty"`
}

// Record is the public summary of a managed temporary app.
type Record struct {
	Revision   string    `json:"revision,omitempty"`
	ID         string    `json:"id"`
	Owner      string    `json:"owner"`
	Kind       string    `json:"kind"`
	Status     string    `json:"status"`
	Cleanup    string    `json:"cleanup"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Generation uint64    `json:"generation"`
	Ready      bool      `json:"ready"`
}

// RuntimeInfo describes the local managed worker and workspace status of an app.
type RuntimeInfo struct {
	Phase     string        `json:"phase"`
	SessionID string        `json:"sessionId,omitempty"`
	Command   string        `json:"command,omitempty"`
	Port      int           `json:"port,omitempty"`
	Root      string        `json:"root,omitempty"`
	Failure   *SetupFailure `json:"failure,omitempty"`
	Problem   string        `json:"problem,omitempty"`
}

// SetupFailure records bounded diagnostic output from the last failed setup run.
type SetupFailure struct {
	UploadID  string    `json:"uploadId"`
	Error     string    `json:"error"`
	Output    string    `json:"output,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Result is the typed reply to an app control Request.
type Result struct {
	MaxBytes SizeLimit            `json:"maxBytes,omitempty"`
	Pairing  *webauth.PairingInfo `json:"pairing,omitempty"`
	Runtime  *RuntimeInfo         `json:"runtime,omitempty"`
	App      *Record              `json:"app,omitempty"`
	Apps     []Record             `json:"apps,omitempty"`
	UploadID string               `json:"uploadId,omitempty"`
	Data     []byte               `json:"data,omitempty"`
	Done     bool                 `json:"done,omitempty"`
	Browsers json.RawMessage      `json:"browsers,omitempty"`
}

// ServerSpec describes one temporary server app launched through the shared
// daemon route manager and service_runtime.
type ServerSpec struct {
	Command string
	Cwd     string
	Port    int
	Env     []string
}

// ServerRunning reports the verified managed worker attempt and loopback socket.
type ServerRunning struct {
	SessionID string
	Upstream  sockdiag.AttributedListener
}

// ManagedWorkers connects temporary apps to the shared daemon route manager
// (service_runtime + demandManager) for exact managed server attempts and bounded setup.
type ManagedWorkers interface {
	StartServer(ctx context.Context, label string, spec ServerSpec) (ServerRunning, error)
	StopServer(ctx context.Context, label string) error
	VerifyServer(ctx context.Context, label string, port int) (sockdiag.AttributedListener, error)
	ReconcileServers(ctx context.Context, active map[string]ServerSpec) error
	RunSetup(ctx context.Context, label, command, cwd string, env []string) (string, error)
}

// ParseWorkerOwner validates legacy pre-cutover worker owner markers so the
// one-time cutover stops only verified legacy managed app workers.
func ParseWorkerOwner(marker string) (string, string, error) {
	label, token, ok := cutString(marker, "\n")
	if !ok || (!hasPrefix(label, "app ") && !hasPrefix(label, "app-setup ")) || len(token) != 32 {
		return "", "", errors.New("app: malformed worker owner marker")
	}
	if _, err := hex.DecodeString(token); err != nil {
		return "", "", errors.New("app: malformed worker owner token")
	}
	return label, token, nil
}

// RandomToken mints a 43-character URL-safe base64 256-bit token.
func RandomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("app: generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// ValidRequestToken checks a client-minted 43-character app request token.
func ValidRequestToken(token string) bool {
	if len(token) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
	return err == nil && len(decoded) == 32
}

func digestBytes(b []byte) string {
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}

func cutString(s, sep string) (string, string, bool) {
	for i := 0; i+len(sep) <= len(s); i++ {
		if s[i:i+len(sep)] == sep {
			return s[:i], s[i+len(sep):], true
		}
	}
	return s, "", false
}

func hasPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

func loopbackUpstream(addr netip.AddrPort) bool {
	if !addr.IsValid() {
		return false
	}
	ip := addr.Addr().Unmap()
	return ip == netip.MustParseAddr("127.0.0.1") || ip == netip.IPv6Loopback()
}
