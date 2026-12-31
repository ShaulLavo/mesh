package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/worker"
)

const (
	// A served session has no client to size it. This is wide enough that a
	// dev server's banner does not wrap when someone attaches to read it.
	servedSessionCols = 120
	servedSessionRows = 40
	servedSessionTerm = "xterm-256color"
	// servedOutputTail is how much output a failed start reads back, before
	// it is cut to the last few lines.
	servedOutputTail = 16 << 10
	servedStopPoll   = 50 * time.Millisecond
)

func labelledCommand(shell, command string) []string { return []string{shell, "-lc", command} }

func demandRequestID(action string) string {
	var random [8]byte
	_, _ = rand.Read(random[:])
	return "serve-" + action + "-" + hex.EncodeToString(random[:])
}

func (l *lifecycle) startLabelled(ctx context.Context, label string, command []string, cwd string, env []string) (string, error) {
	return l.startOwnedLabelled(ctx, label, command, cwd, env, "")
}

func (l *lifecycle) startOwnedLabelled(ctx context.Context, label string, command []string, cwd string, env []string, owner string) (string, error) {
	requestID := demandRequestID("start")
	id, err := l.createSession(ctx, protocol.TypeCreate, requestID, creationRequest{
		command: command, cwd: cwd, cols: servedSessionCols, rows: servedSessionRows,
		term: servedSessionTerm, label: label, env: env, owner: owner,
	})
	// The receipt can go even when publication failed: the route now holds
	// the ID, and the catalog's next reconcile lists the session from disk.
	l.forgetCreation(requestID)
	return id, err
}

// forgetCreation drops the entry that makes a client's retried create
// idempotent. startLabelled never retries a request ID, so its entries would
// only accumulate, one per start.
func (l *lifecycle) forgetCreation(requestID string) {
	l.creationsMu.Lock()
	defer l.creationsMu.Unlock()
	created := l.creations[requestID]
	if created == nil || created.completed == nil {
		return
	}
	l.creationBytes -= created.retainedBytes
	l.completedCreations.Remove(created.completed)
	delete(l.creations, requestID)
}

// stopSession ends a session the way `mesh kill` does and returns once its
// process group is gone. A session that already ended is already stopped.
func (l *lifecycle) stopSession(ctx context.Context, id string) error {
	if _, ended := l.sessionExit(id); ended {
		return nil
	}
	_, err := l.forwardOneShot(ctx, protocol.Control{Type: protocol.TypeKill, RequestID: demandRequestID("stop"), SessionID: id}, l.connectOwned)
	if err != nil {
		if _, ended := l.sessionExit(id); ended {
			return nil
		}
		return err
	}
	// The kill acknowledgement means the process group is gone; the exit
	// record lands a moment later, and a restart must not see it running.
	for {
		if _, ended := l.sessionExit(id); ended {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("session %s: wait for exit record: %w", id, ctx.Err())
		case <-time.After(servedStopPoll):
		}
	}
}

// connectOwned reaches a worker the daemon launched through its own socket.
// Client requests go through the catalog, but a session whose publication
// failed is in no catalog yet and must still be stoppable by its owner.
func (l *lifecycle) connectOwned(ctx context.Context, id protocol.SessionID) (transport.Conn, error) {
	socketPath := paths.Socket(filepath.Join(l.sessionsDir, id.String()))
	var dialer net.Dialer
	stream, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("daemon: connect owned worker %s at %s: %w", id, socketPath, err)
	}
	conn, err := transport.NewStreamConn(stream)
	if err != nil {
		_ = stream.Close()
		return nil, fmt.Errorf("daemon: adapt owned worker %s connection: %w", id, err)
	}
	return conn, nil
}

func (l *lifecycle) sessionExit(id string) (*int, bool) {
	dir := filepath.Join(l.sessionsDir, id)
	meta, err := worker.ReadMeta(dir)
	if err != nil {
		// A missing or unreadable record proves nothing about the worker. Only
		// an exit record or a process group seen gone below ends a session;
		// anything less would let its route launch a second copy.
		return nil, false
	}
	if meta.State == worker.StateExited {
		return meta.ExitCode, true
	}
	// A worker killed outright never writes its exit. Its command led the
	// process group, so a missing group with no worker answering its socket
	// means nothing is left. The socket check matters: a live worker spends a
	// moment draining output between reaping the command and recording why
	// it exited, and that exit status is what a failed start reports.
	if meta.PID <= 0 || !errors.Is(syscall.Kill(-meta.PID, 0), syscall.ESRCH) || !errors.Is(syscall.Kill(meta.PID, 0), syscall.ESRCH) {
		return nil, false
	}
	if l.workerAnswers(id) {
		return nil, false
	}
	// The worker can replace the file we opened above before closing its socket.
	final, err := worker.ReadMeta(dir)
	if err != nil || final.PID != meta.PID {
		return nil, false
	}
	if final.State == worker.StateExited {
		return final.ExitCode, true
	}
	return nil, true
}

// exitRecordable checks the socket before the record: the worker closes its
// socket only after recording the exit, so a worker that stopped answering
// between the two looks has left its record behind.
func (l *lifecycle) exitRecordable(id string) bool {
	if l.workerAnswers(id) {
		return true
	}
	meta, err := worker.ReadMeta(filepath.Join(l.sessionsDir, id))
	return err == nil && meta.State == worker.StateExited
}

func (l *lifecycle) workerAnswers(id string) bool {
	connection, err := net.DialTimeout("unix", paths.Socket(filepath.Join(l.sessionsDir, id)), demandProbeTimeout)
	if err != nil {
		return false
	}
	_ = connection.Close()
	return true
}

func (l *lifecycle) outputTail(ctx context.Context, id string) string {
	var output []byte
	response, err := l.forwardOneShot(ctx, protocol.Control{
		Type: protocol.TypeLogs, RequestID: demandRequestID("logs"), SessionID: id, Tail: servedOutputTail,
	}, l.connectOwned)
	if err == nil {
		output = response.Output
	} else if output, err = worker.ReadLogTail(filepath.Join(l.sessionsDir, id), servedOutputTail); err != nil {
		return ""
	}
	return lastLines(ansi.Strip(string(output)), demandFailureLines, demandFailureLineBytes)
}

type labelledSession struct {
	ID        string
	Reference *session.Reservation
	Command   []string
	Cwd       string
}

// Raw allocations participate even when catalog publication has not completed.
func (l *lifecycle) findLabelled(ctx context.Context, label string) (labelledSession, bool, error) {
	entries, err := os.ReadDir(l.sessionsDir)
	if errors.Is(err, os.ErrNotExist) {
		return labelledSession{}, false, nil
	}
	if err != nil {
		return labelledSession{}, false, fmt.Errorf("daemon: inventory sessions: %w", err)
	}
	var found labelledSession
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return found, false, fmt.Errorf("daemon: discover labelled session: %w", err)
		}
		candidate, err := l.labelledCandidate(ctx, entry, label)
		if err != nil {
			return found, false, err
		}
		if candidate.ID == "" {
			continue
		}
		if found.ID != "" {
			return found, false, fmt.Errorf("multiple sessions may run %s", label)
		}
		found = candidate
	}
	return found, found.ID != "", nil
}

func (l *lifecycle) labelledCandidate(ctx context.Context, entry os.DirEntry, label string) (labelledSession, error) {
	id := entry.Name()
	if !isCanonicalSessionID(id) {
		return labelledSession{}, nil
	}
	dir := filepath.Join(l.sessionsDir, id)
	meta, err := worker.ReadMeta(dir)
	if err != nil {
		return l.unpublishedCandidate(ctx, dir, id, err)
	}
	if meta.ID != id {
		return labelledSession{}, fmt.Errorf("session %s has mismatched metadata", id)
	}
	if meta.State == worker.StateExited || knownOtherBoot(meta.BootID) {
		return labelledSession{}, nil
	}
	if meta.Label != label {
		return labelledSession{}, nil
	}
	return labelledSession{ID: id, Reference: meta.Reservation, Command: meta.Command, Cwd: meta.Cwd}, nil
}

func (l *lifecycle) unpublishedCandidate(ctx context.Context, dir, id string, cause error) (labelledSession, error) {
	ref, reserved := worker.ReservedAllocation(dir)
	if reserved && knownOtherBoot(ref.BootID) {
		return labelledSession{}, nil
	}
	if errors.Is(cause, os.ErrNotExist) && l.abandonedAllocation(ctx, id, ref, reserved) {
		return labelledSession{}, nil
	}
	return labelledSession{}, fmt.Errorf("session %s has unreadable metadata; Mesh cannot rule out a running service: %w", id, cause)
}

func knownOtherBoot(boot string) bool {
	return boot != "" && worker.BootID() != "" && boot != worker.BootID()
}

// abandonedAllocation reports a directory where no command started or can still start.
func (l *lifecycle) abandonedAllocation(ctx context.Context, id string, ref session.Reservation, reserved bool) bool {
	if !reserved {
		return l.abandonedLaunchDir(id, isLaunchRemnant)
	}
	if ref.Purpose.IsExecution() {
		return l.executionNeverStarted(ctx, ref)
	}
	return ref.Purpose == session.Managed && l.abandonedLaunchDir(id, func(fs.DirEntry) bool { return true }) &&
		worker.NeverLaunched(l.sessionsDir, ref)
}

// Failed keyed launches keep their reservation and log. Even a job still
// awaiting dispatch says not_started, so require the exact terminal result.
func (l *lifecycle) executionNeverStarted(ctx context.Context, ref session.Reservation) bool {
	const notStarted = "not_started"
	const pending = "pending"
	journal, err := l.executionJournal()
	if err != nil {
		return false
	}
	b, err := l.executionOutput.Binding(ref.ID, ref.Instance, string(l.host.ID))
	if err != nil || b.Reservation != ref {
		return false
	}
	r, err := journal.Peek(ctx, b)
	if err != nil || r.Phase != executionTerminalPhase || r.Publication != pending {
		return false
	}
	if r.LaunchOutcome != notStarted || r.Result.Termination.Kind != notStarted {
		return false
	}
	_, err = os.Lstat(paths.Socket(filepath.Join(l.sessionsDir, ref.ID)))
	return errors.Is(err, os.ErrNotExist)
}

// Reserve can leave a barrier and staged files before publishing the
// reservation that every worker needs to start. Allow the full launch
// window even for an empty directory. Any other evidence still blocks.
func (l *lifecycle) abandonedLaunchDir(id string, remnant func(fs.DirEntry) bool) bool {
	root, err := os.OpenRoot(l.sessionsDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	dir, err := root.OpenRoot(id)
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !remnant(entry) {
			return false
		}
	}
	// Check freshness last so publication during the scan also blocks.
	info, err := root.Lstat(id)
	if err != nil || !info.IsDir() || time.Since(info.ModTime()) <= worker.DefaultReadyTimeout {
		return false
	}
	held, err := dir.Stat(".")
	return err == nil && os.SameFile(info, held)
}

func isLaunchRemnant(entry fs.DirEntry) bool {
	const barrier = ".barrier"
	const tempPrefix = ".tmp-"
	if !entry.Type().IsRegular() {
		return false
	}
	name := entry.Name()
	return name == paths.Log("") || name == barrier || strings.HasPrefix(name, tempPrefix)
}

type sessionFate int

const (
	sessionUnknown sessionFate = iota
	sessionLive
	sessionEnded
)

type ownedObservation struct {
	process     session.CommandProcess
	fate        sessionFate
	code        *int
	exitedAt    time.Time
	interrupted bool
}

func (l *lifecycle) reserveLabelled(ctx context.Context) (session.Reservation, error) {
	if err := ctx.Err(); err != nil {
		return session.Reservation{}, fmt.Errorf("daemon: reserve managed session: %w", err)
	}
	ref, err := worker.Reserve(l.sessionsDir, session.Managed)
	if err != nil {
		return ref, fmt.Errorf("daemon: reserve managed worker: %w", err)
	}
	return ref, nil
}

// neverLaunched reports an attempt that is over because it never began. Only
// adoption may ask: a start still under way in this daemon looks the same
// until it creates the worker's log.
func (l *lifecycle) neverLaunched(attempt *storage.ServiceAttempt) bool {
	ref := attempt.Reference
	if ref.Validate() != nil || ref.Purpose != session.Managed || attempt.Process != (session.CommandProcess{}) {
		return false
	}
	if !worker.NeverLaunched(l.sessionsDir, ref) {
		return false
	}
	life, _ := worker.ObserveWorkers().Session(filepath.Join(l.sessionsDir, ref.ID), attempt.Process)
	return life == worker.LifeGone
}

func (l *lifecycle) releaseReserved(ref session.Reservation) error {
	return worker.ReleaseReservation(l.sessionsDir, ref) //nolint:wrapcheck // worker names the reservation
}

func (l *lifecycle) startReserved(ctx context.Context, ref session.Reservation, service meshserve.Service) (session.CommandProcess, error) {
	if err := ctx.Err(); err != nil {
		return session.CommandProcess{}, fmt.Errorf("daemon: managed launch cancelled: %w", err)
	}
	env := append([]string(nil), l.env...)
	if env == nil {
		env = os.Environ()
	}
	env = append(env, service.Demand.Env...)
	launched, err := l.launch(worker.LaunchConfig{SessionsDir: l.sessionsDir, HostID: string(l.host.ID), Executable: l.executable,
		Reservation: &ref, Command: labelledCommand(hostShell(), service.Demand.Command), Cwd: service.Demand.Cwd, Env: env,
		Cols: servedSessionCols, Rows: servedSessionRows, Term: servedSessionTerm, Label: service.Label(),
		// A short route ready timeout also bounds the launch. A long one does
		// not keep a wedged worker's launch, or daemon shutdown, waiting past
		// the worker default.
		ReadyTimeout: min(service.Demand.ReadyTimeout, worker.DefaultReadyTimeout)})
	if err != nil {
		return session.CommandProcess{}, err
	}
	if launched.Meta.BootID != ref.BootID || launched.Meta.ID != ref.ID || launched.Meta.Reservation == nil || *launched.Meta.Reservation != ref {
		return session.CommandProcess{}, fmt.Errorf("managed launcher returned another instance")
	}
	if err := l.catalog.Reconcile(ctx); err != nil {
		return launched.Meta.CommandProcess(), publicationError{fmt.Errorf("publish managed session %s: %w", ref.ID, err)}
	}
	return launched.Meta.CommandProcess(), nil
}

func (l *lifecycle) ownedFate(ctx context.Context, attempt *storage.ServiceAttempt) ownedObservation {
	ref := attempt.Reference
	if ref.Validate() != nil || ref.Purpose != session.Managed {
		return ownedObservation{}
	}
	currentBoot := worker.BootID()
	if currentBoot == "" {
		return ownedObservation{}
	}
	if ref.BootID != currentBoot {
		return ownedObservation{fate: sessionEnded, interrupted: true}
	}
	dir := filepath.Join(l.sessionsDir, ref.ID)
	meta, err := worker.ReadMeta(dir)
	// A retired directory no longer holds the command identity. Only the
	// same attempt's durable copy can establish an interruption in that case.
	if errors.Is(err, os.ErrNotExist) && l.missingSessionDir(ref.ID) && worker.CommandGone(ref.ID, attempt.Process) {
		return ownedObservation{fate: sessionEnded, interrupted: true}
	}
	observation := exactObservation(attempt, meta, err)
	if observation.fate != sessionLive || !worker.CommandGone(ref.ID, observation.process) {
		return observation
	}
	// The worker may still be draining output and publishing a normal exit.
	// As in the catalog's scan, reread once it is known to be gone.
	if newUnixWorkerProbe().Probe(ctx, paths.Socket(dir)) == nil {
		return observation
	}
	if life, _ := worker.ObserveWorkers().Session(dir, observation.process); life != worker.LifeGone {
		return observation
	}
	meta, err = worker.ReadMeta(dir)
	final := exactObservation(attempt, meta, err)
	if final.fate == sessionLive && final.process == observation.process {
		return ownedObservation{fate: sessionEnded, interrupted: true}
	}
	return final
}

func (l *lifecycle) missingSessionDir(id string) bool {
	root, err := os.OpenRoot(l.sessionsDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	_, err = root.Lstat(id)
	return errors.Is(err, os.ErrNotExist)
}

func exactObservation(attempt *storage.ServiceAttempt, meta worker.Meta, err error) ownedObservation {
	ref := attempt.Reference
	if err != nil || meta.Reservation == nil || *meta.Reservation != ref || meta.ID != ref.ID || meta.BootID != ref.BootID {
		return ownedObservation{}
	}
	if meta.State == worker.StateExited {
		observation := ownedObservation{fate: sessionEnded, code: meta.ExitCode}
		if meta.ExitedAt != nil {
			observation.exitedAt = *meta.ExitedAt
		}
		return observation
	}
	process := meta.CommandProcess()
	if attempt.Process.PID != 0 && attempt.Process != process {
		return ownedObservation{}
	}
	if meta.State == worker.StateRunning || meta.State == worker.StateDetached {
		return ownedObservation{fate: sessionLive, process: process}
	}
	return ownedObservation{}
}

func (l *lifecycle) stopOwned(ctx context.Context, attempt *storage.ServiceAttempt) error {
	ref := attempt.Reference
	if observation := l.ownedFate(ctx, attempt); observation.fate == sessionEnded {
		return nil
	}
	connect := func(ctx context.Context, id protocol.SessionID) (transport.Conn, error) {
		conn, err := l.connectOwned(ctx, id)
		if err != nil {
			return nil, err
		}
		if l.ownedFate(ctx, attempt).fate != sessionLive {
			_ = conn.Close()
			return nil, fmt.Errorf("session %s instance is unresolved", ref.ID)
		}
		return conn, nil
	}
	_, err := l.forwardOneShot(ctx, protocol.Control{Type: protocol.TypeKill, RequestID: demandRequestID("stop"), SessionID: ref.ID}, connect)
	if err != nil {
		if l.ownedFate(ctx, attempt).fate == sessionEnded {
			return nil
		}
		return err
	}
	for {
		if l.ownedFate(ctx, attempt).fate == sessionEnded {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("session %s: wait for exact exit: %w", ref.ID, ctx.Err())
		case <-time.After(servedStopPoll):
		}
	}
}

// pruneLabelled bounds the ended sessions earlier starts of a route left
// behind, with automatic retention's protections, and returns those removed.
func (l *lifecycle) pruneLabelled(ctx context.Context, label, current string) []string {
	// The catalog learns of a stop on its next pass; without this the
	// session just stopped would still read as running and be kept.
	if err := l.catalog.Reconcile(ctx); err != nil {
		return nil
	}
	removed, err := l.catalog.PruneLabelled(ctx, label, storage.SessionID(current))
	if err != nil {
		log.Printf("daemon: prune %s history: %v", label, err)
	}
	ids := make([]string, len(removed))
	for index, id := range removed {
		ids[index] = string(id)
	}
	return ids
}

// sessionProcesses enumerates live PIDs belonging to session id verified with
// kernel process birth evidence for positive loopback socket attribution.
func (l *lifecycle) sessionProcesses(ctx context.Context, id string) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("session %s: inspect processes: %w", id, err)
	}
	meta, err := worker.ReadMeta(filepath.Join(l.sessionsDir, id))
	if err != nil {
		return nil, fmt.Errorf("session %s: read metadata: %w", id, err)
	}
	if meta.ID != id || meta.PID <= 0 {
		return nil, fmt.Errorf("session %s: no command process recorded", id)
	}
	pids, err := worker.SessionProcessesWithBirth(id, meta.PID, meta.ProcessBirth)
	if err != nil {
		return nil, fmt.Errorf("session %s: inspect processes: %w", id, err)
	}
	return pids, nil
}

// forgetLabelled is a disposable app's explicit Forget: it removes every
// ended session carrying label except keep, the way `mesh rm` does, and still
// refuses live and owner-pinned ones. Route history uses pruneLabelled.
func (l *lifecycle) forgetLabelled(ctx context.Context, label, keep string) {
	// The catalog learns of a stop on its next pass; without this the
	// session just stopped would still read as running and be kept.
	if err := l.catalog.Reconcile(ctx); err != nil {
		return
	}
	sessions, err := l.catalog.List(ctx)
	if err != nil {
		return
	}
	for _, stored := range sessions {
		if string(stored.ID) == keep || stored.State == storage.StateRunning || stored.State == storage.StateDetached {
			continue
		}
		meta, err := worker.ReadMeta(filepath.Join(l.sessionsDir, string(stored.ID)))
		if err != nil || meta.Label != label {
			continue
		}
		_, _ = l.remove(ctx, protocol.Control{Type: protocol.TypeRemove, RequestID: demandRequestID("forget"), SessionID: string(stored.ID)})
	}
}
