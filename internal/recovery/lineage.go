package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/shaul/mesh/internal/agentresume"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/session"
)

const (
	lineageName = "recovery-lineage.json"
	// ordinaryClaim holds the intent of every recovery except an agent's.
	ordinaryClaim = "recovery-intent.json"

	// reservationName is the allocation a worker's launcher keeps.
	reservationName = ".reservation"

	stateRunning  = "running"
	stateDetached = "detached"
	stateExited   = "exited"
)

// ErrLineageUnclear refuses a new replacement because another session may
// already continue the source.
var ErrLineageUnclear = errors.New("recovery: this session may already continue in another one")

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

// includes compares the instance only where both sides recorded it.
func (l lineage) includes(wanted ancestor) bool {
	return slices.ContainsFunc(l.Sessions, func(earlier ancestor) bool {
		if earlier.ID != wanted.ID {
			return false
		}
		return earlier.Instance == "" || wanted.Instance == "" || earlier.Instance == wanted.Instance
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
	var ref session.Reservation
	if err := readTransaction(filepath.Join(cfg.SessionsDir, parent, reservationName), &ref); err == nil {
		saved.Sessions[0].Instance = ref.Instance
	}
	earlier := readLineage(cfg, parent, append(visited, id))
	return lineage{Sessions: append(saved.Sessions, earlier.Sessions...), Broken: earlier.Broken}
}

// mayBeReplacement judges a session without readable metadata by the purpose
// of its allocation.
func mayBeReplacement(dir string, metaErr error) bool {
	var ref session.Reservation
	err := readTransaction(filepath.Join(dir, reservationName), &ref)
	if err == nil {
		return ref.Purpose == session.Recovery
	}
	return !errors.Is(err, os.ErrNotExist) || !errors.Is(metaErr, os.ErrNotExist)
}

// continuation finds the attempt that continues source after one of its
// replacements was forgotten. Forget proves only that this one session ended,
// so nothing new may start while a later attempt exists or may still run. The
// result is nil when every later attempt ended and was forgotten too. The
// attempt in except belongs to the caller. A conversation limits the search to
// attempts that may hold it.
func continuation(ctx context.Context, cfg Config, source Source, except string, conversation *agentresume.Recipe) (*Result, error) {
	claimed, readable := claimedReplacements(cfg, source.ID)
	forgotten := func(claim ancestor) bool { return sessionRemoved(cfg.SessionsDir, claim.ID) }
	if readable && !slices.ContainsFunc(claimed, forgotten) {
		return nil, nil //nolint:nilnil // the source's own claims still answer for every attempt
	}
	entries, err := os.ReadDir(cfg.SessionsDir)
	if err != nil {
		return nil, fmt.Errorf("recovery: look for later attempts of session %s: %w", source.ID, err)
	}
	search := laterAttempts{cfg: cfg, source: source, claimed: claimed, conversation: conversation}
	for _, entry := range entries {
		id, err := session.ParseID(entry.Name())
		if err != nil || id != entry.Name() || id == source.ID || id == except {
			continue
		}
		search.inspect(ctx, id)
	}
	return search.result()
}

// laterAttempts keeps the attempt that best continues a source, and the
// reasons why nothing new may start.
type laterAttempts struct {
	cfg          Config
	source       Source
	claimed      []ancestor
	conversation *agentresume.Recipe

	latest *Source
	depth  int
	// mayRun outranks an ended attempt. ended does not: it cannot run unless
	// someone recovers it.
	mayRun, ended error
}

func (l *laterAttempts) inspect(ctx context.Context, id string) {
	chain := readLineage(l.cfg, id, nil)
	descends := l.descends(chain)
	if !descends && !chain.Broken {
		return
	}
	found, err := l.cfg.Runtime.Inspect(ctx, id)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		l.mayRun = fmt.Errorf("session %s: %w: %w", l.source.ID, ErrLineageUnclear, err)
		return
	}
	if !found.Published {
		l.addReserved(found, chain)
		return
	}
	if !l.mayHoldConversation(found) {
		return
	}
	if descends {
		l.add(found, len(chain.Sessions))
		return
	}
	l.addUnknown(found)
}

// descends also accepts a chain that names a replacement of the source. That
// joins the two sides of a forgotten session that kept no lineage itself.
func (l *laterAttempts) descends(chain lineage) bool {
	source := ancestor{ID: l.source.ID}
	if l.source.Reservation != nil {
		source.Instance = l.source.Reservation.Instance
	}
	return chain.includes(source) || slices.ContainsFunc(l.claimed, chain.includes)
}

func (l *laterAttempts) add(attempt Source, depth int) {
	if l.latest != nil && !l.improves(attempt, depth) {
		return
	}
	l.latest, l.depth = &attempt, depth
}

func (l *laterAttempts) improves(attempt Source, depth int) bool {
	if liveSource(attempt) != liveSource(*l.latest) {
		return liveSource(attempt)
	}
	return depth > l.depth
}

func (l *laterAttempts) addReserved(attempt Source, chain lineage) {
	if neverRuns(l.cfg, l.source.ID, attempt, chain) {
		return
	}
	l.mayRun = fmt.Errorf("session %s: %w: session %s was reserved for a recovery and Mesh cannot tell whether that one started. You can start a new session now. Session %s can be recovered after the next restart of this host",
		l.source.ID, ErrLineageUnclear, attempt.ID, l.source.ID)
}

// addUnknown refuses beside an attempt whose origin is lost. It may be a copy
// of the source's work, and even an ended one can be recovered into one.
func (l *laterAttempts) addUnknown(attempt Source) {
	if liveSource(attempt) {
		l.mayRun = fmt.Errorf("session %s: %w: session %s is %s, and Mesh no longer knows where it came from. It may continue the work of %s or be unrelated. Attach to %s to see what it runs. If it is unrelated, leave it alone and start a new session",
			l.source.ID, ErrLineageUnclear, attempt.ID, attempt.State, l.source.ID, attempt.ID)
		return
	}
	l.ended = fmt.Errorf("session %s: %w: session %s is %s, and Mesh no longer knows where it came from. It may continue the work of %s or be unrelated. If it continues that work, recover %s. Otherwise start a new session. Session %s can be recovered once you no longer need %s and forget it",
		l.source.ID, ErrLineageUnclear, attempt.ID, attempt.State, l.source.ID, attempt.ID, l.source.ID, attempt.ID)
}

func (l *laterAttempts) result() (*Result, error) {
	if l.mayRun != nil && (l.latest == nil || l.latest.State == stateExited) {
		return nil, l.mayRun
	}
	if l.latest == nil {
		return nil, l.ended
	}
	return &Result{SessionID: l.latest.ID, RecoveredFrom: l.latest.RecoveredFrom, Cwd: l.latest.Cwd, Existing: true, State: l.latest.State}, nil
}

// mayHoldConversation is true for every attempt unless a conversation is
// wanted. Then a plain shell counts only when its record shows that someone
// resumed the conversation in it.
func (l *laterAttempts) mayHoldConversation(attempt Source) bool {
	wanted := l.conversation
	if wanted == nil {
		return true
	}
	record, err := Read(filepath.Join(l.cfg.SessionsDir, attempt.ID))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return true
	}
	if held := record.Agent; held != nil && held.Lifecycle != agentresume.Closed && held.Provider == wanted.Provider && held.ConversationID == wanted.ConversationID {
		return true
	}
	if resumed := attempt.AgentResume; resumed != nil {
		return resumed.Provider == wanted.Provider && resumed.ConversationID == wanted.ConversationID
	}
	return !opensShell(attempt)
}

func opensShell(attempt Source) bool {
	if len(attempt.Command) != 1 {
		return false
	}
	return attempt.Command[0] == attempt.Shell || IsShell(attempt.Command[0])
}

// IsShell recognizes the shells that Mesh can recover a directory from.
func IsShell(executable string) bool {
	switch filepath.Base(executable) {
	case "sh", "bash", "zsh", "fish", "dash", "ksh", "mksh", "ash":
		return true
	default:
		return false
	}
}

func resultOrZero(result *Result) Result {
	if result == nil {
		return Result{}
	}
	return *result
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
		return attempt.Unlaunched || lineageUnfinished(cfg, sourceID, attempt)
	}
	parent := chain.Sessions[0].ID
	if parent != sourceID && sessionRemoved(cfg.SessionsDir, parent) {
		return false
	}
	return !claims(cfg, parent, attempt.ID)
}

// lineageUnfinished reports an attempt whose recovery is still writing its
// lineage, or stopped there. The intent that could start it comes later.
func lineageUnfinished(cfg Config, sourceID string, attempt Source) bool {
	path := filepath.Join(cfg.SessionsDir, attempt.ID, lineageName)
	if exists(path + temporarySuffix) {
		return true
	}
	// That recovery may have finished the file since the first look.
	chain := readLineage(cfg, attempt.ID, nil)
	return len(chain.Sessions) > 0 && neverRuns(cfg, sourceID, attempt, chain)
}

// claimedReplacements lists the replacements every claim of a source names.
// The second result is false when a claim cannot be read.
func claimedReplacements(cfg Config, sourceID string) ([]ancestor, bool) {
	dir := filepath.Join(cfg.SessionsDir, sourceID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var claimed []ancestor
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
		claimed = append(claimed, ancestor{ID: saved.Launch.ID, Instance: saved.Launch.Reservation.Instance})
	}
	return claimed, readable
}

// claims reports whether sourceID names replacementID, or might.
func claims(cfg Config, sourceID, replacementID string) bool {
	claimed, readable := claimedReplacements(cfg, sourceID)
	return !readable || slices.ContainsFunc(claimed, func(claim ancestor) bool { return claim.ID == replacementID })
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
