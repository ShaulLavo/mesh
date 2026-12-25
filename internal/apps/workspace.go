package apps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/shaul/mesh/internal/transfer"
)

const (
	maxFailureOutput = 4 << 10
	maxActiveUploads = 32
	uploadTTL        = time.Hour
	downloadTTL      = 2 * time.Minute
	maxDownloadSnaps = 8
)

type workspaceState struct {
	MaxBytes     SizeLimit     `json:"maxBytes,omitempty"`
	Root         string        `json:"root,omitempty"`
	PreviousRoot string        `json:"previousRoot,omitempty"`
	RouteSlot    string        `json:"routeSlot,omitempty"`
	Command      string        `json:"command,omitempty"`
	Port         int           `json:"port,omitempty"`
	Env          []string      `json:"env,omitempty"`
	SessionID    string        `json:"sessionId,omitempty"`
	Phase        string        `json:"phase,omitempty"`
	Problem      string        `json:"problem,omitempty"`
	Failure      *SetupFailure `json:"failure,omitempty"`
}

type uploadState struct {
	MaxBytes  SizeLimit `json:"maxBytes,omitempty"`
	Size      int64     `json:"size,omitempty"`
	Completed bool      `json:"completed,omitempty"`
	Record    *Record   `json:"record,omitempty"`
}

type heldStaging struct {
	path string
	dir  *os.File
}

func (h *heldStaging) release() {
	if h.dir != nil {
		_ = h.dir.Close()
		h.dir = nil
	}
}

var errStagingGone = errors.New("app: staging directory was removed")

func (r *Runtime) ensureDataRoot() error {
	if r.cfg.DataRoot == "" {
		return errors.New("app: workload data root is not configured")
	}
	if r.cfg.CheckHosting != nil {
		if err := r.cfg.CheckHosting(0, r.cfg.DataRoot); err != nil {
			return err
		}
	}
	if err := validateDataRoot(r.cfg.DataRoot); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(r.cfg.DataRoot, "uploads"), 0o700); err != nil {
		return fmt.Errorf("app: create uploads directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(r.cfg.DataRoot, "apps"), 0o700); err != nil {
		return fmt.Errorf("app: create apps directory: %w", err)
	}
	return nil
}

func (r *Runtime) uploadPath(id string) string {
	return filepath.Join(r.cfg.DataRoot, "uploads", id+".tar.gz")
}

func (r *Runtime) openUploadsRoot() (*os.Root, error) {
	root, err := os.OpenRoot(r.cfg.DataRoot)
	if err != nil {
		return nil, fmt.Errorf("app: open workload root: %w", err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat("uploads")
	if err != nil {
		return nil, fmt.Errorf("app: inspect uploads: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("app: uploads is not a directory")
	}
	uploads, err := root.OpenRoot("uploads")
	if err != nil {
		return nil, fmt.Errorf("app: open uploads: %w", err)
	}
	return uploads, nil
}

func (r *Runtime) sweepStaging() {
	if r.cfg.DataRoot == "" {
		return
	}
	uploads, err := r.openUploadsRoot()
	if err != nil {
		return
	}
	defer func() { _ = uploads.Close() }()
	entries, err := fs.ReadDir(uploads.FS(), ".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "staging-") {
			continue
		}
		dir, err := lockDir(uploads, entry.Name(), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			continue
		}
		_ = uploads.RemoveAll(entry.Name())
		_ = dir.Close()
	}
}

func (r *Runtime) lockStaging() (*heldStaging, error) {
	uploads, err := r.openUploadsRoot()
	if err != nil {
		return nil, err
	}
	defer func() { _ = uploads.Close() }()
	for range 8 {
		token, err := RandomToken()
		if err != nil {
			return nil, err
		}
		name := "staging-" + token[:16]
		if err := uploads.Mkdir(name, 0o700); err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return nil, fmt.Errorf("app: create staging: %w", err)
		}
		dir, err := lockDir(uploads, name, syscall.LOCK_EX)
		if errors.Is(err, errStagingGone) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &heldStaging{path: filepath.Join(r.cfg.DataRoot, "uploads", name), dir: dir}, nil
	}
	return nil, errors.New("app: could not hold a staging directory")
}

func lockDir(root *os.Root, name string, how int) (*os.File, error) {
	dir, err := root.Open(name)
	if err != nil {
		return nil, errors.Join(errStagingGone, err)
	}
	if err := syscall.Flock(int(dir.Fd()), how); err != nil {
		return nil, errors.Join(fmt.Errorf("app: lock staging %s: %w", name, err), dir.Close())
	}
	current, err := root.Lstat(name)
	held, heldErr := dir.Stat()
	if err != nil || heldErr != nil || !os.SameFile(current, held) {
		return nil, errors.Join(errStagingGone, dir.Close())
	}
	return dir, nil
}

func (r *Runtime) removeWorkload(path string) error {
	if path == "" || r.cfg.DataRoot == "" {
		return nil
	}
	appsDir := filepath.Join(r.cfg.DataRoot, "apps")
	rel, err := filepath.Rel(appsDir, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("app: refused removal outside managed apps root: %s", path)
	}
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("app: remove workspace %s: %w", path, err)
	}
	return nil
}

// ServerEnvironment returns the deterministic environment passed to managed
// app server and setup workers so daemon restarts adopt live attempts cleanly.
func ServerEnvironment(port int, root string, extra []string) []string {
	env := slices.Clone(extra)
	return append(env,
		fmt.Sprintf("PORT=%d", port),
		"HOST=127.0.0.1",
		"XDG_CACHE_HOME="+filepath.Join(root, ".cache"),
		"npm_config_cache="+filepath.Join(root, ".cache", "npm"),
		"PIP_CACHE_DIR="+filepath.Join(root, ".cache", "pip"),
		"UV_CACHE_DIR="+filepath.Join(root, ".cache", "uv"),
	)
}

func (r *Runtime) appEnvironment(port int, root string, extra []string) []string {
	return ServerEnvironment(port, root, extra)
}

// Resolve only after checking retries against the original request and
// locking the revision. Setup belongs to the new upload alone.
func resolveUpdateRecipe(q *Request, current *appSnapshot) error {
	if q.Kind != KeepKind {
		return validateRecipe(*q)
	}
	if q.Command != "" || q.Port != 0 {
		return errors.New("app: cannot keep the existing recipe and supply a command or port")
	}
	q.Kind = current.record.Kind
	if q.Kind == kindServer {
		q.Command, q.Port = current.ws.Command, current.ws.Port
		if len(q.Env) == 0 {
			q.Env = current.ws.Env
		}
	}
	return validateRecipe(*q)
}

func validateRecipe(q Request) error {
	kind := q.Kind
	if kind == "" {
		kind = kindStatic
	}
	if kind != kindStatic && kind != kindServer {
		return errors.New("app: unknown runtime kind")
	}
	if kind == kindServer && (q.Command == "" || q.Port < 1024 || q.Port > 65535) {
		return errors.New("app: server requires --run and --port 1024..65535")
	}
	if len(q.Command) > 8192 || len(q.Setup) > 8192 || len(q.Env) > 64 {
		return errors.New("app: recipe exceeds limits")
	}
	totalEnv := 0
	for _, env := range q.Env {
		totalEnv += len(env)
		if len(env) > 8192 || totalEnv > 64<<10 {
			return errors.New("app: environment exceeds limits")
		}
		key, _, ok := strings.Cut(env, "=")
		if !ok || key == "" || key == "HOME" || key == "CODEX_HOME" || strings.ContainsAny(key, "\x00\r\n") {
			return errors.New("app: invalid environment")
		}
	}
	return nil
}

func decodeWorkspace(raw json.RawMessage) workspaceState {
	var ws workspaceState
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &ws)
	}
	return ws
}

func encodeWorkspace(ws workspaceState) json.RawMessage {
	raw, err := json.Marshal(ws)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

func decodeUploadState(raw json.RawMessage) uploadState {
	var st uploadState
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &st)
	}
	return st
}

func encodeUploadState(st uploadState) json.RawMessage {
	raw, err := json.Marshal(st)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("app: resolve path: %w", err)
	}
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(abs)
		if err == nil {
			return filepath.Join(append([]string{resolved}, missing...)...), nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("app: resolve path: %w", err)
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return "", fmt.Errorf("app: resolve path: %w", err)
		}
		missing = append([]string{filepath.Base(abs)}, missing...)
		abs = parent
	}
}

func pathWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func trimFailureOutput(out string) string {
	if len(out) <= maxFailureOutput {
		return out
	}
	return out[len(out)-maxFailureOutput:]
}

func (r *Runtime) downloadChunk(ctx context.Context, q Request) (Result, error) {
	if !ValidID(q.ID) {
		return Result{}, errors.New("app: invalid app ID")
	}
	entry := r.entryFor(q.ID)
	if entry == nil {
		return Result{}, errors.New("app: app not found for this owner")
	}
	snap := entry.snapshot.Load()
	if snap.record.Owner != r.ownerID || snap.record.Status != statusActive {
		return Result{}, errors.New("app: app unavailable for download")
	}
	if snap.ws.Root == "" {
		return Result{}, errors.New("app: app workspace missing")
	}
	r.downloadMu.Lock()
	defer r.downloadMu.Unlock()
	r.expireDownloadsLocked()
	file, err := r.ensureDownloadSnapLocked(ctx, q.ID, snap.ws.Root, snap.ws.MaxBytes)
	if err != nil {
		return Result{}, err
	}
	chunk, err := transfer.ReadFileChunk(file, q.Offset)
	if err != nil {
		if errors.Is(err, transfer.ErrOffsetMismatch) {
			return Result{}, errors.New("app: invalid download offset")
		}
		return Result{}, fmt.Errorf("app: read download chunk: %w", err)
	}
	return Result{MaxBytes: snap.ws.MaxBytes, Data: chunk.Data, Done: chunk.Done}, nil
}

type downloadSnap struct {
	root      string
	file      *os.File
	expiresAt time.Time
}

func (r *Runtime) ensureDownloadSnapLocked(ctx context.Context, id, root string, limit SizeLimit) (*os.File, error) {
	if existing := r.downloads[id]; existing != nil && existing.root == root && r.cfg.Now().Before(existing.expiresAt) {
		return existing.file, nil
	}
	if old := r.downloads[id]; old != nil {
		_ = old.file.Close()
		delete(r.downloads, id)
	}
	if len(r.downloads) >= maxDownloadSnaps {
		for k, v := range r.downloads {
			_ = v.file.Close()
			delete(r.downloads, k)
			break
		}
	}
	tmp, err := os.CreateTemp(filepath.Join(r.cfg.DataRoot, "uploads"), "dl-*.tar.gz")
	if err != nil {
		return nil, fmt.Errorf("app: create download archive: %w", err)
	}
	_ = os.Remove(tmp.Name())
	if _, err := Pack(ctx, root, tmp, limit); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("app: pack download archive: %w", err)
	}
	r.downloads[id] = &downloadSnap{root: root, file: tmp, expiresAt: r.cfg.Now().Add(downloadTTL)}
	return tmp, nil
}

func (r *Runtime) expireDownloadsLocked() {
	now := r.cfg.Now()
	for id, snap := range r.downloads {
		if !now.Before(snap.expiresAt) {
			_ = snap.file.Close()
			delete(r.downloads, id)
		}
	}
}

func (r *Runtime) closeDownloads() {
	r.downloadMu.Lock()
	defer r.downloadMu.Unlock()
	for id, snap := range r.downloads {
		_ = snap.file.Close()
		delete(r.downloads, id)
	}
}
