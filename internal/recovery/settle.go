package recovery

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/session"
)

// settleTimeout bounds how long Forget waits for a recovery of the source.
const settleTimeout = 2 * time.Second

// SettleEnded completes the claim that started session id. Its caller has
// shown that the session ended and is about to forget it. That is the last
// moment to record this, because afterwards nothing tells the ended launch
// from one that may still start.
func SettleEnded(ctx context.Context, sessionsDir, hostID, id string) error {
	dir := filepath.Join(sessionsDir, id)
	var ended struct {
		RecoveredFrom string               `json:"recoveredFrom"`
		Reservation   *session.Reservation `json:"reservation"`
	}
	if err := readTransaction(paths.Meta(dir), &ended); err != nil || ended.RecoveredFrom == "" || ended.Reservation == nil || exists(paths.Launching(dir)) {
		return nil //nolint:nilerr // only a published recovery has a claim to settle
	}
	source := filepath.Join(sessionsDir, ended.RecoveredFrom)
	replacement := Source{RecoveredFrom: ended.RecoveredFrom, Reservation: ended.Reservation}
	if _, open := openClaim(source, hostID, replacement); !open {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, settleTimeout)
	defer cancel()
	unlock, err := lockSource(ctx, source)
	if err != nil {
		return fmt.Errorf("record that session %s ended: session %s: %w", id, ended.RecoveredFrom, err)
	}
	defer unlock()
	saved, open := openClaim(source, hostID, replacement)
	if !open {
		return nil
	}
	saved.Phase = phaseComplete
	if err := writeTransaction(source, intentName(saved), saved); err != nil {
		return fmt.Errorf("record that session %s ended: session %s: %w", id, ended.RecoveredFrom, err)
	}
	return nil
}

// openClaim finds the unfinished claim that launched exactly this replacement.
func openClaim(dir, hostID string, replacement Source) (intent, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return intent{}, false
	}
	for _, entry := range entries {
		if entry.Name() != ordinaryClaim && !validAgentClaim(entry.Name()) {
			continue
		}
		saved, err := readIntentNamed(dir, hostID, replacement.RecoveredFrom, entry.Name())
		if err == nil && saved.Phase != phaseComplete && matchesReplacement(saved, replacement) {
			return saved, true
		}
	}
	return intent{}, false
}
