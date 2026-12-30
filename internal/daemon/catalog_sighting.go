package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/worker"
)

// sighting is what one session directory says before anything confirms it.
type sighting struct {
	// session is the row the record describes. Its state is what the record
	// claims, which settle alone may turn into an end.
	session storage.Session
	// revision is the directory before its record was read. It is zero for a
	// session whose directory shows no record.
	revision directoryRevision
	command  session.CommandProcess
	exitedAt time.Time
	// otherBoot means the record names an earlier boot, so nothing answers at
	// its socket.
	otherBoot bool
	// problem is why the record cannot be used.
	problem error
}

func (s sighting) id() storage.SessionID { return s.session.ID }

func (s sighting) recordedExit() bool {
	return s.problem == nil && s.session.State == storage.StateExited
}

// living is the row of a session that is not over, whatever its record says.
func (s sighting) living() storage.Session {
	current := s.session
	if !liveState(current.State) {
		current.State = storage.StateRunning
	}
	current.ExitCode = nil
	return current
}

func liveState(state storage.SessionState) bool {
	return state == storage.StateRunning || state == storage.StateDetached
}

// sight reads one session directory. It returns false for a directory that
// holds no session to report. Whatever is wrong with one record stays with
// that session and says nothing about the sessions next to it.
func (c *Catalog) sight(entry os.DirEntry) (sighting, bool) {
	name := entry.Name()
	revision, err := c.observeDirectory(entry)
	if errors.Is(err, os.ErrNotExist) {
		return sighting{}, false
	}
	if err != nil {
		return c.unusable(name, session.CommandProcess{}, err)
	}
	dir := filepath.Join(c.sessionsDir, name)
	_, err = os.Lstat(paths.Launching(dir))
	if err == nil {
		return sighting{}, false
	}
	if !errors.Is(err, os.ErrNotExist) {
		return c.unusable(name, session.CommandProcess{}, fmt.Errorf("daemon: inspect launching session %s: %w", name, err))
	}
	current, found := c.readRecord(name)
	current.revision = revision
	return current, found
}

func (c *Catalog) readRecord(name string) (sighting, bool) {
	dir := filepath.Join(c.sessionsDir, name)
	meta, err := worker.ReadMeta(dir)
	if err != nil {
		return c.unreadable(dir, err)
	}
	if !meta.HasTerminal() {
		return sighting{}, false
	}
	current, live, err := sessionFromMeta(c.host.ID, name, meta)
	if err != nil {
		seen, found := c.unusable(name, meta.CommandProcess(), err)
		if state := storage.SessionState(meta.State); liveState(state) {
			seen.session.State = state
		}
		return seen, found
	}
	seen := sighting{session: current, command: meta.CommandProcess()}
	currentBoot := c.bootID()
	seen.otherBoot = meta.BootID != "" && currentBoot != "" && meta.BootID != currentBoot
	if !live {
		seen.exitedAt = *meta.ExitedAt
	}
	return seen, true
}

// unreadable reports a session directory without readable metadata.
func (c *Catalog) unreadable(dir string, cause error) (sighting, bool) {
	if worker.ReservedPurpose(dir).IsPipe() {
		return sighting{}, false
	}
	// Anything but absent metadata is a damaged record, most likely a torn
	// write from power loss. This runs before the Unix socket exists, so
	// failing here would leave no way in to repair it. The session is reported
	// so that it stays visible.
	if !errors.Is(cause, os.ErrNotExist) {
		return c.unusable(filepath.Base(dir), session.CommandProcess{}, cause)
	}
	// A directory with no metadata at all is a reservation whose marker has
	// not landed yet. It belongs to a create still in flight, so it is not
	// this scan's to report on. Forgotten metadata may already be gone after
	// an interrupted retirement: that intent stays in the scan until cleanup
	// finishes.
	if _, err := os.Lstat(paths.Forgotten(dir)); err != nil {
		return sighting{}, false
	}
	return c.unusable(filepath.Base(dir), session.CommandProcess{}, cause)
}

// unusable reports a session whose record cannot be trusted. The session is
// real: the directory exists and something created it. What the catalog
// already knew about it is kept, so a record that stays broken is not a new
// observation on every scan. It returns false when the directory name is not a
// session ID at all, in which case there is nothing to record.
func (c *Catalog) unusable(directory string, command session.CommandProcess, cause error) (sighting, bool) {
	text := cause.Error()
	if c.problems[directory] != text && c.scannedProblems[directory] != text {
		log.Printf("daemon: session directory %s has unusable metadata: %v", directory, cause)
	}
	c.scannedProblems[directory] = text
	if !isCanonicalSessionID(directory) {
		return sighting{}, false
	}
	id := storage.SessionID(directory)
	known, exists := c.previous[id]
	if !exists {
		known = storage.Session{
			ID:        id,
			HostID:    c.host.ID,
			Command:   []string{"unknown"},
			CreatedAt: c.now(),
			State:     storage.StateRunning,
		}
	}
	return sighting{session: known, command: command, problem: cause}, true
}

// answers asks a session's worker. An unusable record is no reason not to
// ask: its worker can be in perfect health.
func (c *Catalog) answers(ctx context.Context, current sighting) bool {
	if c.knownOver(current) || current.recordedExit() || current.otherBoot {
		return false
	}
	return c.probe.Probe(ctx, paths.Socket(c.sessionDir(current.id()))) == nil
}

func (c *Catalog) sessionDir(id storage.SessionID) string {
	return filepath.Join(c.sessionsDir, string(id))
}

func (c *Catalog) knownOver(current sighting) bool {
	revision, over := c.over[current.id()]
	return over && current.revision != (directoryRevision{}) && revision == current.revision
}

// vanished is every live session the scan did not come across: its directory
// is gone, or no longer looks like a session.
func (c *Catalog) vanished(seen map[storage.SessionID]bool) []sighting {
	var gone []sighting
	for _, id := range slices.Sorted(maps.Keys(c.previous)) {
		if previous := c.previous[id]; !seen[id] && liveState(previous.State) {
			gone = append(gone, sighting{session: previous})
		}
	}
	return gone
}

// settle decides which of the sessions that did not answer are over. It is
// the only place that ends a session in the catalog: listing, removal,
// retention and history all act on the state it leaves.
func (c *Catalog) settle(unsettled []sighting) []storage.Session {
	var table WorkerTable
	if slices.ContainsFunc(unsettled, func(current sighting) bool { return !c.knownOver(current) }) {
		table = c.workers()
	}
	settled := make([]storage.Session, 0, len(unsettled))
	for _, current := range unsettled {
		if c.knownOver(current) {
			settled = append(settled, c.ended(current))
			continue
		}
		life, doubt := table.Session(c.sessionDir(current.id()), current.command)
		switch {
		case life == worker.LifeGone:
			settled = append(settled, c.ended(c.reread(current)))
		case life == worker.LifeFinishing && current.recordedExit():
			c.scannedExitedAt[current.id()] = current.exitedAt
			settled = append(settled, current.session)
		default:
			c.doubts.note(current.id(), doubt)
			settled = append(settled, current.living())
		}
	}
	return settled
}

// reread takes the record again now that its worker is gone. A clean worker
// records its exit before it leaves, so the record read before can be stale
// and must not turn a normal exit into an interruption.
func (c *Catalog) reread(before sighting) sighting {
	if before.problem != nil || before.recordedExit() || before.revision == (directoryRevision{}) {
		return before
	}
	after, found := c.readRecord(string(before.id()))
	if !found {
		return before
	}
	after.revision = before.revision
	return after
}

// ended is the row of a session whose processes are known to be gone.
func (c *Catalog) ended(current sighting) storage.Session {
	if current.revision != (directoryRevision{}) {
		c.scannedOver[current.id()] = current.revision
	}
	if current.recordedExit() {
		c.scannedExitedAt[current.id()] = current.exitedAt
		return current.session
	}
	over := current.session
	over.State, over.ExitCode = storage.StateInterrupted, nil
	return over
}

// sessionDoubts holds why some sessions cannot be called running or over.
// Listings read them while a scan collects the next ones.
type sessionDoubts struct {
	mu        sync.RWMutex
	published map[storage.SessionID]string
	noted     map[storage.SessionID]string
}

func (d *sessionDoubts) note(id storage.SessionID, reason string) {
	if reason == "" {
		return
	}
	if d.noted == nil {
		d.noted = make(map[storage.SessionID]string)
	}
	d.noted[id] = reason
}

// begin drops what an earlier scan noted without completing.
func (d *sessionDoubts) begin() { d.noted = nil }

// publish makes the noted doubts current and returns the sessions whose doubt
// changed.
func (d *sessionDoubts) publish() []storage.SessionID {
	d.mu.Lock()
	defer d.mu.Unlock()
	var changed []storage.SessionID
	for id, reason := range d.noted {
		if d.published[id] != reason {
			changed = append(changed, id)
		}
	}
	for id := range d.published {
		if d.noted[id] == "" {
			changed = append(changed, id)
		}
	}
	d.published, d.noted = d.noted, nil
	return changed
}

func (d *sessionDoubts) of(id storage.SessionID) string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.published[id]
}

// Doubt says why a session cannot be called running or over, or nothing for a
// session whose state is known.
func (c *Catalog) Doubt(id storage.SessionID) string { return c.doubts.of(id) }
