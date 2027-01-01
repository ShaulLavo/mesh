package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/session"
)

// forgetTimeout bounds how long Forget waits for a recovery that holds a lock.
const forgetTimeout = 2 * time.Second

// HoldForForget keeps recovery away from session id while its caller removes
// or marks it. Without it, a recovery that has reserved a replacement could
// still start that one after the source of id found nothing left to wait for.
//
// A caller settles the source's claim under this hold, so the order is always
// a session and then the one it came from. Recovery holds only one lock.
func HoldForForget(ctx context.Context, sessionsDir, id string) (func(), error) {
	dir := filepath.Join(sessionsDir, id)
	lock := filepath.Join(dir, lockName)
	created := !exists(lock)
	release, err := lockForForget(ctx, dir, id)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, nil // without a directory there is nothing to recover
	}
	if err != nil || !created {
		return release, err
	}
	return func() {
		// The file itself marks history that automatic cleanup keeps, so a
		// refused removal must not leave one where there was none.
		_ = os.Remove(lock)
		release()
	}, nil
}

func lockForForget(ctx context.Context, dir, id string) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, forgetTimeout)
	defer cancel()
	release, err := lockSource(ctx, dir)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("session %s is being recovered right now; try again in a moment", id)
	}
	return release, err
}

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
	unlock, err := lockForForget(ctx, source, ended.RecoveredFrom)
	if err != nil {
		return fmt.Errorf("record that session %s ended: %w", id, err)
	}
	defer unlock()
	saved, open := openClaim(source, hostID, replacement)
	if !open {
		return nil
	}
	saved.Phase, saved.Ended = phaseComplete, true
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
