package local

import (
	"context"
	"crypto/ed25519"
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
)

const (
	maxManifestSize = 16 << 10
	checkBudget     = 3 * time.Minute
	pollInterval    = time.Hour
	unreadyRetry    = 30 * time.Second
	busyRetry       = 2 * time.Second
)

type Updater struct {
	executable string
	stateDir   string
	build      release.Build
	key        ed25519.PublicKey
	keyErr     error
	http       *http.Client
	releases   string
	requests   chan struct{}

	mu      sync.Mutex
	handoff *os.File
	launch  func(context.Context, trialRecord, *os.File) (*os.File, error)
	ready   func() bool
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

func New(stateDir, executable string, build release.Build, ready func() bool) *Updater {
	u := &Updater{
		executable: executable,
		stateDir:   stateDir,
		build:      build,
		http:       http.DefaultClient,
		releases:   ReleaseBaseURL,
		requests:   make(chan struct{}, 1),
		ready:      ready,
	}
	if isStableTag(build.Version) && !build.Modified {
		u.key, u.keyErr = TrustedKey()
	}
	u.launch = u.armWatcher
	configureFixtureSource(u)
	return u
}

var errBaselineUnready = errors.New("the running Mesh daemon is not ready; restore its configured listeners before updating")

func (u *Updater) Resume() error { return Resume(u.stateDir, u.executable, false) }

func (u *Updater) Status() *release.UpdateStatus { return Status(u.stateDir) }

// CanRequest reports why this installation cannot run a signed update check.
func (u *Updater) CanRequest() error {
	if u.keyErr != nil {
		return u.keyErr
	}
	if u.key == nil {
		return errors.New("only stable Mesh release builds carry the update key; install a release to update")
	}
	record, err := readTrial(u.stateDir)
	if err != nil {
		return err
	}
	if record.Phase != "" {
		return errUpdateBusy
	}
	if !u.ready() {
		return errBaselineUnready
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
	timer := time.NewTimer(pollInterval)
	defer timer.Stop()
	for ctx.Err() == nil {
		installed, err := u.Check(ctx)
		delay := nextPoll(ctx, report, err)
		if installed {
			restart()
			return
		}
		timer.Reset(delay)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-u.requests:
		}
	}
}

func nextPoll(ctx context.Context, report func(error), err error) time.Duration {
	if errors.Is(err, errBaselineUnready) {
		return unreadyRetry
	}
	// The watcher of a finished trial keeps the lock until it exits. A request
	// accepted in that moment must not wait for the next poll.
	if errors.Is(err, errUpdateBusy) {
		return busyRetry
	}
	if err != nil && ctx.Err() == nil {
		report(err)
	}
	return pollInterval
}

// Check reports whether the managed binary was replaced. Once it is replaced,
// the daemon must restart even if a final write fails. The watcher can recover it.
func (u *Updater) Check(ctx context.Context) (bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.handoff != nil {
		return false, nil
	}
	if u.key == nil || u.keyErr != nil {
		return false, u.keyErr
	}
	lock, err := lockExecutable(u.executable)
	if err != nil {
		return false, err
	}
	defer lock.Close() //nolint:errcheck // the watcher keeps its own descriptor after handoff
	return u.checkLocked(ctx, lock)
}

func (u *Updater) checkLocked(ctx context.Context, lock *os.File) (bool, error) {
	record, err := readTrial(u.stateDir)
	if err != nil || record.Phase != "" {
		return false, err
	}
	if !u.ready() {
		return false, errBaselineUnready
	}
	ctx, cancel := context.WithTimeout(ctx, checkBudget)
	defer cancel()
	public := u.key
	tag, err := u.latest(ctx)
	if err != nil {
		return false, err
	}
	order, err := release.CompareVersions(tag, u.build.Version)
	if err != nil {
		return false, fmt.Errorf("compare Mesh update tag: %w", err)
	}
	if order <= 0 || record.Tag == tag && (record.Result == rolledBack || record.Result == failed) {
		return false, nil
	}
	url := u.releases + "/download/" + tag + "/"
	manifest, err := u.fetchManifest(ctx, public, tag, url)
	if err != nil {
		return false, err
	}
	asset, err := manifest.asset(u.build.Platform)
	if err != nil {
		return false, err
	}
	return u.install(ctx, tag, url, asset, lock)
}

// TrustedKey returns the release key embedded in this binary, or nil for a
// build linked without one.
func TrustedKey() (ed25519.PublicKey, error) {
	if release.UpdateKey == "" {
		return nil, nil
	}
	key, err := release.ParseUpdatePublicKey(release.UpdateKey)
	if err != nil {
		return nil, fmt.Errorf("embedded update key: %w", err)
	}
	return key, nil
}

// shortError limits the text of an error that quotes a server's answer in full,
// such as a malformed redirect address.
type shortError struct{ err error }

func (e shortError) Error() string { return fmt.Sprintf("%.400s", e.err.Error()) }

func (e shortError) Unwrap() error { return e.err }

// latest reads the newest tag from the redirect that GitHub's web address for
// the latest release answers with. The GitHub API limits unauthenticated
// requests per network address, so machines behind one address can use it up.
func (u *Updater) latest(ctx context.Context) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.releases+"/latest", nil)
	if err != nil {
		return "", fmt.Errorf("prepare latest Mesh release request: %w", err)
	}
	client := *u.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("find the latest Mesh release: %w", shortError{err})
	}
	_ = response.Body.Close()
	if response.StatusCode < 300 || response.StatusCode > 399 {
		return "", fmt.Errorf("find the latest Mesh release: GitHub answered HTTP %d", response.StatusCode)
	}
	location, err := response.Location()
	if err != nil {
		return "", fmt.Errorf("find the latest Mesh release: %w", shortError{err})
	}
	if location.String() == u.releases {
		return "", errors.New("GitHub has no published Mesh release")
	}
	tag, ok := strings.CutPrefix(location.String(), u.releases+"/tag/")
	if !ok || !isStableTag(tag) {
		return "", fmt.Errorf("GitHub redirected the latest Mesh release to %.200q, which is not a stable Mesh tag", location.Redacted())
	}
	return tag, nil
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
	if response.StatusCode == http.StatusNotFound {
		_ = response.Body.Close()
		return nil, fmt.Errorf("download Mesh update %s: HTTP 404; the release may still be uploading its files", filepath.Base(request.URL.Path))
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
