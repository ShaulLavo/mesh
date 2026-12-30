package local

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/release"
	"golang.org/x/sys/unix"
)

const (
	armed       = "armed"
	trial       = "trial"
	rollingBack = "rolling_back"
	committed   = "committed"
	rolledBack  = "rolled_back"
	failed      = "failed"
)

var errUpdateBusy = errors.New("Mesh installation or update is in progress; try again after it finishes")

type trialRecord struct {
	release.UpdateStatus
	From       trialImage `json:"from"`
	To         trialImage `json:"to"`
	WatcherPID int        `json:"watcherPid,omitempty"`
	// Deadline is a reading of the awake clock of Boot, not a date.
	Deadline time.Time `json:"deadline"`
	Boot     string    `json:"boot,omitempty"`
	Healthy  healthy   `json:"healthy,omitzero"`
}

// healthy is the time since which every sample of one daemon was healthy. The
// record keeps it so that a replaced watcher does not begin the soak again.
type healthy struct {
	PID   int       `json:"pid"`
	Since time.Time `json:"since"` // on the awake clock, like the deadline
}

type trialImage struct {
	Tag          string `json:"tag"`
	Digest       string `json:"digest"`
	StateVersion int    `json:"stateVersion"`
}

func image(build release.Build) trialImage {
	return trialImage{Tag: build.Version, Digest: build.Digest, StateVersion: build.StateVersion}
}

func trialPath(state string) string { return filepath.Join(state, "update", "trial.json") }

func readTrial(state string) (trialRecord, error) {
	var record trialRecord
	file, err := os.Open(trialPath(state)) //nolint:gosec // fixed name in private daemon state
	if errors.Is(err, os.ErrNotExist) {
		return record, nil
	}
	if err != nil {
		return record, fmt.Errorf("open Mesh update trial: %w", err)
	}
	defer file.Close() //nolint:errcheck // read-only
	raw, err := readAtMost(file, 8<<10)
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		return record, fmt.Errorf("decode Mesh update trial: %w", err)
	}
	if !record.valid() {
		return record, errors.New("invalid Mesh update trial record")
	}
	return record, nil
}

func (r trialRecord) valid() bool {
	if r.Tag != r.To.Tag || !r.From.valid() || !r.To.valid() || r.Deadline.IsZero() ||
		r.To.Digest == r.From.Digest || r.To.StateVersion < r.From.StateVersion {
		return false
	}
	switch r.Phase {
	case armed, trial:
		return r.Result == ""
	case rollingBack:
		return r.Result == "" && r.From.StateVersion == r.To.StateVersion
	case "":
		return r.Result == committed || r.Result == rolledBack || r.Result == failed
	default:
		return false
	}
}

func (i trialImage) valid() bool {
	digest, err := hex.DecodeString(i.Digest)
	return err == nil && len(digest) == sha256.Size && isStableTag(i.Tag) && i.StateVersion > 0
}

// Status reports a snapshot of the durable update status for host.info.
func Status(state string) *release.UpdateStatus {
	record, err := readTrial(state)
	if err != nil || record.Tag == "" {
		return nil
	}
	return &record.UpdateStatus
}

func writeTrial(state string, record trialRecord) error {
	path := trialPath(state)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create Mesh update directory: %w", err)
	}
	if err := syncParent(filepath.Dir(path)); err != nil {
		return err
	}
	return replaceFile(path, 0600, func(out *os.File) error {
		return json.NewEncoder(out).Encode(record)
	})
}

func clearTrial(state string) error {
	path := trialPath(state)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear Mesh update trial: %w", err)
	}
	return syncParent(path)
}

func replaceFile(path string, mode os.FileMode, write func(*os.File) error) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".mesh-replace-*")
	if err != nil {
		return fmt.Errorf("stage %s: %w", filepath.Base(path), err)
	}
	defer os.Remove(file.Name()) //nolint:errcheck // the rename normally removes the staging name
	err = write(file)
	if err == nil {
		err = errors.Join(file.Chmod(mode), file.Sync())
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace %s: %w", filepath.Base(path), err)
	}
	return syncParent(path)
}

func fileDigest(path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // managed executable or its recovery copy
	if err != nil {
		return "", fmt.Errorf("open Mesh executable: %w", err)
	}
	defer file.Close() //nolint:errcheck // read-only
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("hash Mesh executable: %w", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func lockExecutable(executable string) (*os.File, error) {
	file, err := os.OpenFile(executable+".lock", os.O_CREATE|os.O_RDONLY, 0600) //nolint:gosec // owner-managed executable directory
	if err != nil {
		return nil, fmt.Errorf("open Mesh installation lock: %w", err)
	}
	err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errUpdateBusy
		}
		return nil, fmt.Errorf("lock Mesh installation: %w", err)
	}
	// Close releases this descriptor. LOCK_UN would also unlock its duplicates
	// in the watcher, which must hold the same open file description.
	return file, nil
}
