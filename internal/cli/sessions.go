package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/worker"
)

// Liveness distinguishes a stopped worker from an inconclusive socket probe.
type Liveness uint8

const (
	LivenessUnknown Liveness = iota
	LivenessAlive
	LivenessGone
)

// Session combines worker metadata with the latest socket observation.
type Session struct {
	worker.Meta
	Dir      string
	Liveness Liveness
	// UnknownReason says why a session with unknown liveness can be called
	// neither running nor over.
	UnknownReason string
}

// State returns the state to display, reconciling what the worker last wrote
// with what is actually true now.
func (s Session) State() string {
	switch {
	case s.Liveness == LivenessAlive && s.Meta.State == worker.StateDetached:
		return worker.StateDetached
	case s.Liveness == LivenessAlive:
		return worker.StateRunning
	case s.Meta.State == worker.StateExited:
		return worker.StateExited
	case s.Liveness == LivenessUnknown:
		return s.Meta.State
	default:
		// A session that claimed to be running but has no socket did not exit
		// cleanly: its worker was killed or the machine rebooted underneath it.
		return worker.StateInterrupted
	}
}

func (s Session) listedState() (string, *int) {
	state := s.State()
	// A worker can still answer while saving its final result. Keep the code for the exited row.
	if s.Meta.State == worker.StateExited && state == worker.StateRunning {
		return state, nil
	}
	return state, s.ExitCode
}

// List returns every session this host knows about, most recently updated first.
func List() ([]Session, error) {
	stateDir, err := paths.StateDirPath()
	if err != nil {
		return nil, fmt.Errorf("locate sessions state directory: %w", err)
	}
	root := filepath.Join(stateDir, "s")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) && sessionDirectoryAbsent(root) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read sessions: %w", err)
	}

	rows := make([]sessionListingRow, len(entries))
	jobs := make(chan int)
	workers := sync.OnceValue(worker.ObserveWorkers)
	var probes sync.WaitGroup
	for range min(8, len(entries)) {
		probes.Go(func() {
			for i := range jobs {
				rows[i] = readSessionListingRow(filepath.Join(root, entries[i].Name()), workers)
			}
		})
	}
	for i, entry := range entries {
		if entry.IsDir() {
			jobs <- i
		}
	}
	close(jobs)
	probes.Wait()
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].activeAt.After(rows[j].activeAt) })
	var out []Session
	for _, row := range rows {
		if row.current.Dir != "" {
			out = append(out, row.current)
		}
	}
	return out, nil
}

func sessionDirectoryAbsent(path string) bool {
	for {
		_, err := os.Lstat(path)
		if !errors.Is(err, os.ErrNotExist) {
			info, err := os.Stat(path)
			return err == nil && info.IsDir()
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

type sessionListingRow struct {
	current  Session
	activeAt time.Time
}

func readSessionListingRow(dir string, workers func() worker.WorkerTable) sessionListingRow {
	current, ok := readLocalSession(dir, workers)
	if !ok {
		return sessionListingRow{}
	}
	activity := protocol.SessionInfo{CreatedAt: current.CreatedAt, LastAttachedAt: current.LastAttachedAt}
	if saved, err := recovery.Read(current.Dir); err == nil && saved.SessionID == current.ID {
		activity.Recovery = &saved
	}
	return sessionListingRow{current: current, activeAt: activity.LastActiveAt()}
}

func readLocalSession(dir string, workers func() worker.WorkerTable) (Session, bool) {
	if _, err := os.Lstat(paths.Forgotten(dir)); err == nil {
		return Session{}, false
	}
	// Unpublished workers may have metadata before their socket accepts clients.
	if _, err := os.Lstat(paths.Launching(dir)); err == nil {
		return Session{}, false
	}
	meta, err := worker.ReadMeta(dir)
	if err != nil || !meta.HasTerminal() {
		return Session{}, false
	}
	liveness, reason := probeLiveness(dir, &meta, workers)
	return Session{Meta: meta, Dir: dir, Liveness: liveness, UnknownReason: reason}, true
}

// ErrNoLocalSession reports that an ID names no session on this host. It is
// distinct from a failure to read the session directory: the caller falls back
// to the remote catalog on the former and must never swallow the latter.
var ErrNoLocalSession = errors.New("session not found on this host")

// Find returns the session with the given ID.
func Find(id string) (Session, error) {
	id = session.NormalizeID(id)
	name := filepath.Base(id)
	if name == "." || name == ".." || name != id {
		return Session{}, fmt.Errorf("no session %s on this host: %w", id, ErrNoLocalSession)
	}
	dir, err := paths.SessionDir(name)
	if err != nil {
		return Session{}, fmt.Errorf("locate session %s: %w", id, err)
	}
	entry, err := os.Lstat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Session{}, fmt.Errorf("read session %s directory: %w", id, err)
	}
	if err == nil && entry.IsDir() {
		if current, ok := readLocalSession(dir, worker.ObserveWorkers); ok && current.ID == id {
			return current, nil
		}
	}
	return Session{}, fmt.Errorf("no session %s on this host: %w", id, ErrNoLocalSession)
}

// Latest returns the most recent session that may still accept attachment.
func Latest() (Session, error) {
	all, err := List()
	if err != nil {
		return Session{}, err
	}
	var skipped []protocol.SessionInfo
	for _, s := range all {
		if s.Liveness == LivenessGone || !liveState(s.State()) {
			continue
		}
		if s.UnknownReason == "" {
			return s, nil
		}
		skipped = append(skipped, protocol.SessionInfo{ID: s.ID, State: s.State(), UnknownReason: s.UnknownReason})
	}
	if err := skippedUnknownError("this host", skipped); err != nil {
		return Session{}, err
	}
	return Session{}, fmt.Errorf("no live sessions on this host")
}

var probeWorker = func(socket string) error {
	conn, err := net.DialTimeout("unix", socket, 500*time.Millisecond)
	if err != nil {
		return fmt.Errorf("probe worker socket %s: %w", socket, err)
	}
	_ = conn.Close()
	return nil
}

func probeLiveness(dir string, meta *worker.Meta, workers func() worker.WorkerTable) (Liveness, string) {
	return socketLiveness(dir, meta, workers, func() error { return probeWorker(paths.Socket(dir)) })
}

// socketLiveness asks a session's worker, and the host's processes when it
// does not answer. A refused socket alone proves nothing: macOS also refuses
// when a living worker's queue is full.
func socketLiveness(dir string, meta *worker.Meta, workers func() worker.WorkerTable, probe func() error) (Liveness, string) {
	bootID := worker.BootID()
	if meta.BootID == "" || bootID == "" || meta.BootID == bootID {
		err := probe()
		if err == nil {
			return LivenessAlive, ""
		}
		if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) {
			return LivenessUnknown, ""
		}
	}
	life, reason := workers().Session(dir, meta.CommandProcess())
	if life == worker.LifeRunning && meta.State == worker.StateExited {
		return LivenessAlive, ""
	}
	if life != worker.LifeGone {
		return LivenessUnknown, reason
	}
	// The worker writes its exit before removing the socket. A failed dial
	// can therefore make the metadata read before the probe stale.
	refreshed, err := worker.ReadMeta(dir)
	if err != nil {
		return LivenessUnknown, ""
	}
	*meta = refreshed
	return LivenessGone, ""
}

// Spawn starts a detached worker for command and returns the new session once
// its socket is accepting connections.
func Spawn(ctx context.Context, command []string, cwd string) (Session, error) {
	stateDir, err := paths.StateDir()
	if err != nil {
		return Session{}, fmt.Errorf("locate local state: %w", err)
	}
	host, _, err := identity.LoadOrCreate(stateDir)
	if err != nil {
		return Session{}, fmt.Errorf("load local host identity: %w", err)
	}
	sessionsDir, err := paths.SessionsDir()
	if err != nil {
		return Session{}, fmt.Errorf("locate local sessions: %w", err)
	}

	cols, rows := 80, 24
	if w, h, err := term.GetSize(os.Stdout.Fd()); err == nil && w > 0 {
		cols, rows = w, h
	}
	launched, err := worker.LaunchDetached(ctx, worker.LaunchConfig{
		LocalClient: true,
		SessionsDir: sessionsDir,
		HostID:      host.ID,
		Command:     command,
		Cwd:         cwd,
		Env:         os.Environ(),
		Term:        clientTerm(),
		Depth:       SessionDepth() + 1,
		Cols:        cols,
		Rows:        rows,
	})
	if err != nil {
		return Session{}, fmt.Errorf("start local session: %w", err)
	}
	return Session{Meta: launched.Meta, Dir: launched.Dir, Liveness: LivenessAlive}, nil
}
