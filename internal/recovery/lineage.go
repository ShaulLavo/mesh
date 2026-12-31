package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/session"
)

const (
	lineageName = "recovery-lineage.json"
	// ordinaryClaim holds the intent of every recovery except an agent's.
	ordinaryClaim = "recovery-intent.json"

	stateRunning  = "running"
	stateDetached = "detached"
	stateExited   = "exited"
)

// ErrLineageUnclear refuses a new replacement because an earlier attempt that
// lost its link to the source may still run.
var ErrLineageUnclear = errors.New("recovery: an earlier attempt may still run")

type ancestor struct {
	ID       string `json:"id"`
	Instance string `json:"instance,omitempty"`
}

// lineage names every session a replacement came from, nearest first. It is
// stored with the replacement, so forgetting a session in between keeps it.
type lineage struct {
	Version  int        `json:"version"`
	Sessions []ancestor `json:"sessions"`
	// Broken means an earlier session was already gone when this was written.
	Broken bool `json:"broken,omitempty"`
}

func (l lineage) includes(source Source) bool {
	return slices.ContainsFunc(l.Sessions, func(earlier ancestor) bool {
		if earlier.ID != source.ID {
			return false
		}
		return earlier.Instance == "" || source.Reservation == nil || earlier.Instance == source.Reservation.Instance
	})
}

// writeLineage runs before the replacement's intent is saved, so no worker
// ever runs without it.
func writeLineage(cfg Config, source Source, replacementID string) error {
	parent := ancestor{ID: source.ID}
	if source.Reservation != nil {
		parent.Instance = source.Reservation.Instance
	}
	earlier := readLineage(cfg, source.ID, nil)
	saved := lineage{Version: 1, Sessions: slices.Insert(earlier.Sessions, 0, parent), Broken: earlier.Broken}
	return writeTransaction(filepath.Join(cfg.SessionsDir, replacementID), lineageName, saved)
}

// readLineage follows metadata for sessions recovered before lineage was
// recorded. Any step it cannot confirm leaves the result broken.
func readLineage(cfg Config, id string, visited []string) lineage {
	var saved lineage
	dir := filepath.Join(cfg.SessionsDir, id)
	err := readTransaction(filepath.Join(dir, lineageName), &saved)
	if err == nil && saved.Version == 1 && len(saved.Sessions) > 0 {
		return saved
	}
	if !errors.Is(err, os.ErrNotExist) {
		return lineage{Broken: true}
	}
	var meta struct {
		RecoveredFrom string `json:"recoveredFrom"`
	}
	if err := readTransaction(paths.Meta(dir), &meta); err != nil {
		return lineage{Broken: mayBeReplacement(dir, err)}
	}
	parent := meta.RecoveredFrom
	if parent == "" {
		return lineage{}
	}
	saved.Sessions = []ancestor{{ID: parent}}
	if slices.Contains(visited, parent) || sessionRemoved(cfg.SessionsDir, parent) || !claims(cfg, parent, id) {
		saved.Broken = true
		return saved
	}
	earlier := readLineage(cfg, parent, append(visited, id))
	return lineage{Sessions: append(saved.Sessions, earlier.Sessions...), Broken: earlier.Broken}
}

// mayBeReplacement judges a session without readable metadata by the purpose
// of its allocation.
func mayBeReplacement(dir string, metaErr error) bool {
	var ref session.Reservation
	err := readTransaction(filepath.Join(dir, ".reservation"), &ref)
	if err == nil {
		return ref.Purpose == session.Recovery
	}
	return !errors.Is(err, os.ErrNotExist) || !errors.Is(metaErr, os.ErrNotExist)
}

// continuation finds the attempt that continues source after one of its
// replacements was forgotten. Forget proves only that this one session ended,
// so nothing new may start while a later attempt exists or may still run. The
// result is nil when every later attempt ended and was forgotten too. The
// attempt in except belongs to the caller.
func continuation(ctx context.Context, cfg Config, source Source, except string) (*Result, error) {
	if !lostReplacement(cfg, source.ID) {
		return nil, nil //nolint:nilnil // the source's own claims still answer for every attempt
	}
	entries, err := os.ReadDir(cfg.SessionsDir)
	if err != nil {
		return nil, fmt.Errorf("recovery: look for later attempts of session %s: %w", source.ID, err)
	}
	var found laterAttempts
	for _, entry := range entries {
		id, err := session.ParseID(entry.Name())
		if err != nil || id != entry.Name() || id == source.ID || id == except {
			continue
		}
		chain := readLineage(cfg, id, nil)
		attempt, err := laterAttempt(ctx, cfg, source, id, chain)
		found.add(attempt, len(chain.Sessions), err)
	}
	return found.result()
}

// laterAttempts keeps the attempt that best continues a source.
type laterAttempts struct {
	latest  *Source
	depth   int
	unclear error
}

func (l *laterAttempts) add(attempt *Source, depth int, err error) {
	if err != nil {
		l.unclear = err
		return
	}
	if attempt == nil || l.latest != nil && !l.improves(*attempt, depth) {
		return
	}
	l.latest, l.depth = attempt, depth
}

func (l *laterAttempts) improves(attempt Source, depth int) bool {
	if liveSource(attempt) != liveSource(*l.latest) {
		return liveSource(attempt)
	}
	return depth > l.depth
}

func (l *laterAttempts) result() (*Result, error) {
	if l.unclear != nil && (l.latest == nil || l.latest.State == stateExited) {
		return nil, l.unclear
	}
	if l.latest == nil {
		return nil, nil //nolint:nilnil // every later attempt ended and was forgotten
	}
	return &Result{SessionID: l.latest.ID, RecoveredFrom: l.latest.RecoveredFrom, Cwd: l.latest.Cwd, Existing: true, State: l.latest.State}, nil
}

func resultOrZero(result *Result) Result {
	if result == nil {
		return Result{}
	}
	return *result
}

// laterAttempt returns nil for a session that did not come from source, or
// that cannot run any more.
func laterAttempt(ctx context.Context, cfg Config, source Source, id string, chain lineage) (*Source, error) {
	descends := chain.includes(source)
	if !descends && !chain.Broken {
		return nil, nil //nolint:nilnil // an unrelated session is an ordinary answer
	}
	found, err := cfg.Runtime.Inspect(ctx, id)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil //nolint:nilnil // so is a removed one
	}
	if err != nil {
		return nil, fmt.Errorf("session %s: %w: %w", source.ID, ErrLineageUnclear, err)
	}
	if !found.Published && neverRuns(cfg, source.ID, found, chain) {
		return nil, nil //nolint:nilnil // and one that never started
	}
	if !found.Published {
		return nil, fmt.Errorf("session %s: %w: session %s was reserved for a later attempt and Mesh cannot tell whether it started; restart the host before you recover this session, or start a new one",
			source.ID, ErrLineageUnclear, id)
	}
	if descends {
		return &found, nil
	}
	if !liveSource(found) {
		return nil, nil //nolint:nilnil // it ended, whatever it came from
	}
	return nil, fmt.Errorf("session %s: %w: session %s is %s and Mesh cannot tell which session it was recovered from; attach to it or end it with mesh kill %s, or start a new session",
		source.ID, ErrLineageUnclear, id, found.State, id)
}

func liveSource(source Source) bool {
	return source.State == stateRunning || source.State == stateDetached
}

// neverRuns reports an unpublished attempt that nothing can start. A worker
// starts only after its source's intent names it, in the boot it was reserved.
func neverRuns(cfg Config, sourceID string, attempt Source, chain lineage) bool {
	if ref := attempt.Reservation; ref != nil && ref.BootID != "" && cfg.BootID != "" && ref.BootID != cfg.BootID {
		return true
	}
	if len(chain.Sessions) == 0 {
		return attempt.Unlaunched
	}
	parent := chain.Sessions[0].ID
	if parent != sourceID && sessionRemoved(cfg.SessionsDir, parent) {
		return false
	}
	return !claims(cfg, parent, attempt.ID)
}

// claimedReplacements lists the replacements every claim of a source names.
// The second result is false when a claim cannot be read.
func claimedReplacements(cfg Config, sourceID string) ([]string, bool) {
	dir := filepath.Join(cfg.SessionsDir, sourceID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var ids []string
	readable := true
	for _, entry := range entries {
		if entry.Name() != ordinaryClaim && !validAgentClaim(entry.Name()) {
			continue
		}
		saved, err := readIntentNamed(dir, cfg.HostID, sourceID, entry.Name())
		if err != nil {
			readable = false
			continue
		}
		ids = append(ids, saved.Launch.ID)
	}
	return ids, readable
}

// claims reports whether sourceID names replacementID, or might.
func claims(cfg Config, sourceID, replacementID string) bool {
	ids, readable := claimedReplacements(cfg, sourceID)
	return !readable || slices.Contains(ids, replacementID)
}

func lostReplacement(cfg Config, sourceID string) bool {
	ids, readable := claimedReplacements(cfg, sourceID)
	return !readable || slices.ContainsFunc(ids, func(id string) bool { return sessionRemoved(cfg.SessionsDir, id) })
}

// sessionRemoved reports a session that was forgotten, even when its cleanup
// stopped halfway. A reservation without its marker never started either.
func sessionRemoved(sessionsDir, id string) bool {
	dir := filepath.Join(sessionsDir, id)
	return exists(paths.Forgotten(dir)) || !exists(paths.Meta(dir)) && !exists(paths.Launching(dir))
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, os.ErrNotExist)
}
