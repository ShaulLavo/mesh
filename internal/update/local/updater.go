package local

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/updategate"
)

const (
	latestReleaseURL = "https://api.github.com/repos/" + Project + "/releases/latest"
	downloadBaseURL  = "https://github.com/" + Project + "/releases/download/"
	publicKeyFile    = "mesh-update.pub"
	maxManifestSize  = 16 << 10
	maxLatestSize    = 256 << 10
	checkBudget      = 3 * time.Minute
	pollInterval     = time.Hour
)

type Updater struct {
	executable string
	stateDir   string
	build      release.Build
	http       *http.Client
	latestURL  string
	assetBase  string
	requests   chan struct{}

	mu             sync.Mutex
	waitingForSync bool
	restartReady   bool
}

// ManagedExecutable identifies the running command in the installer-owned directory.
func ManagedExecutable(executingPath string) (string, error) {
	if !filepath.IsAbs(executingPath) || filepath.Base(executingPath) != "mesh" {
		return "", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate managed Mesh installation: %w", err)
	}
	managedDir, err := filepath.EvalSymlinks(filepath.Join(home, ".local", "bin"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve the managed command directory: %w", err)
	}
	executingDir, err := filepath.EvalSymlinks(filepath.Dir(executingPath))
	if err != nil {
		return "", fmt.Errorf("resolve the running command directory: %w", err)
	}
	if executingDir != managedDir {
		return "", nil
	}
	managedPath := filepath.Join(managedDir, "mesh")
	info, err := os.Lstat(managedPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect the managed command: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", nil
	}
	return managedPath, nil
}

func New(stateDir, executable string, build release.Build) *Updater {
	u := &Updater{
		executable: executable,
		stateDir:   stateDir,
		build:      build,
		http:       http.DefaultClient,
		latestURL:  latestReleaseURL,
		assetBase:  downloadBaseURL,
		requests:   make(chan struct{}, 1),
	}
	configureFixtureSource(u)
	return u
}

// CanRequest reports why this installation cannot run a signed update check.
func (u *Updater) CanRequest() error {
	if err := updategate.Check(u.stateDir); err != nil {
		return fmt.Errorf("check bridge activation: %w", err)
	}
	key, err := u.readKey()
	if err != nil {
		return err
	}
	if key == nil {
		return errors.New("a stable Mesh build and the owner's mesh-update.pub file are required")
	}
	return nil
}

// Request schedules the same check as polling. The local control can reply
// before any network work or graceful daemon shutdown begins.
func (u *Updater) Request() {
	select {
	case u.requests <- struct{}{}:
	default:
	}
}

func (u *Updater) Run(ctx context.Context, report func(error), restart func()) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		installed, err := u.Check(ctx)
		if err != nil && ctx.Err() == nil {
			report(err)
		}
		if installed {
			restart()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-u.requests:
		}
	}
}

// Check serializes publication and reports true once the replacement's name
// is durable. If its final barrier fails, the next check retries that barrier.
func (u *Updater) Check(ctx context.Context) (bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.restartReady {
		return false, nil
	}
	if u.waitingForSync {
		return u.syncReplacement()
	}
	if err := updategate.Check(u.stateDir); err != nil {
		if errors.Is(err, updategate.ErrUpdating) {
			return false, nil
		}
		return false, fmt.Errorf("check bridge activation: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, checkBudget)
	defer cancel()
	public, err := u.readKey()
	if err != nil || public == nil {
		return false, err
	}
	tag, err := u.latest(ctx)
	if err != nil {
		return false, err
	}
	order, err := release.CompareVersions(tag, u.build.Version)
	if err != nil {
		return false, fmt.Errorf("compare Mesh update tag: %w", err)
	}
	if order <= 0 {
		return false, nil
	}
	url := u.assetBase + tag + "/"
	manifest, err := u.fetchManifest(ctx, public, tag, url)
	if err != nil {
		return false, err
	}
	asset, err := manifest.asset(u.build.Platform)
	if err != nil {
		return false, err
	}
	if err := u.install(ctx, tag, url, asset); err != nil {
		return false, err
	}
	u.waitingForSync = true
	return u.syncReplacement()
}

func (u *Updater) readKey() (ed25519.PublicKey, error) {
	if !isStableTag(u.build.Version) || u.build.Modified {
		return nil, nil
	}
	return ReadPublicKey(u.stateDir)
}

func ReadPublicKey(stateDir string) (ed25519.PublicKey, error) {
	f, err := os.Open(filepath.Join(stateDir, publicKeyFile)) //nolint:gosec // the key has a fixed basename in the owner-managed local state root
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open update public key: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := readAtMost(f, 128)
	if err != nil {
		return nil, err
	}
	return ParsePublicKey(string(data))
}

func ParsePublicKey(value string) (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(value))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("mesh-update.pub must contain one base64 Ed25519 public key")
	}
	return ed25519.PublicKey(key), nil
}

type latestRelease struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

func (u *Updater) latest(ctx context.Context) (string, error) {
	data, err := u.downloadSmall(ctx, u.latestURL, maxLatestSize)
	if err != nil {
		return "", err
	}
	var latest latestRelease
	if err := json.Unmarshal(data, &latest); err != nil {
		return "", fmt.Errorf("decode latest GitHub release: %w", err)
	}
	if latest.Draft || latest.Prerelease || !isStableTag(latest.Tag) {
		return "", errors.New("GitHub latest release did not provide a stable Mesh tag")
	}
	return latest.Tag, nil
}

func (u *Updater) fetchManifest(ctx context.Context, public ed25519.PublicKey, tag, url string) (Manifest, error) {
	manifest, err := u.downloadSmall(ctx, url+ManifestName, maxManifestSize)
	if err != nil {
		return Manifest{}, err
	}
	signature, err := u.downloadSmall(ctx, url+SignatureName, ed25519.SignatureSize)
	if err != nil {
		return Manifest{}, err
	}
	return verifyManifest(public, tag, manifest, signature)
}

func (u *Updater) downloadSmall(ctx context.Context, url string, limit int64) ([]byte, error) {
	response, err := u.get(ctx, url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	return readAtMost(response.Body, limit)
}

func (u *Updater) get(ctx context.Context, url string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("prepare Mesh update download: %w", err)
	}
	response, err := u.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("download Mesh update: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return nil, fmt.Errorf("download Mesh update %s: HTTP %d", filepath.Base(request.URL.Path), response.StatusCode)
	}
	return response, nil
}

func readAtMost(r io.Reader, limit int64) ([]byte, error) {
	buf, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read Mesh update: %w", err)
	}
	if int64(len(buf)) > limit {
		return nil, fmt.Errorf("Mesh update data exceeds %d bytes", limit)
	}
	return buf, nil
}
