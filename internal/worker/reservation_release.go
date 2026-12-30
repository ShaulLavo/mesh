package worker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/session"
)

const (
	reservationName      = ".reservation"
	reservationBarrier   = ".barrier"
	reservationStagedTag = ".tmp-"
)

// NeverLaunched reports that ref started no worker. The reservation itself is
// the durable evidence, so it also holds for a daemon that did not make it. A
// launch creates the worker's log before it starts anything, and a session
// directory is only ever emptied and removed once nothing can run in it.
func NeverLaunched(root string, ref session.Reservation) bool {
	names, err := allocationFiles(root, ref.ID)
	if errors.Is(err, fs.ErrNotExist) {
		return rootExists(root)
	}
	if err != nil || slices.ContainsFunc(names, func(name string) bool { return !unusedFile(name) }) {
		return false
	}
	if len(names) == 0 {
		return true
	}
	saved, reserved := ReservedAllocation(filepath.Join(root, ref.ID))
	return reserved && saved == ref
}

// ReleaseReservation gives back an allocation whose start launched nothing.
// It can be repeated until it succeeds, and refuses a directory that holds
// anything a session would leave.
func ReleaseReservation(root string, ref session.Reservation) error {
	names, err := allocationFiles(root, ref.ID)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("release reservation %s: %w", ref.ID, err)
	}
	dir := filepath.Join(root, ref.ID)
	if saved, reserved := ReservedAllocation(dir); reserved && saved != ref {
		return fmt.Errorf("release reservation %s: it belongs to another start", ref.ID)
	}
	log := filepath.Base(paths.Log(dir))
	for _, name := range names {
		if name != log && !unusedFile(name) {
			return fmt.Errorf("release reservation %s: its directory holds %s", ref.ID, name)
		}
	}
	// The reservation goes last, so an interrupted release still shows that
	// nothing was launched.
	slices.SortFunc(names, func(a, b string) int { return releaseOrder(a) - releaseOrder(b) })
	for _, name := range names {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("release reservation %s: %w", ref.ID, err)
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("release reservation %s: %w", ref.ID, err)
	}
	return nil
}

func releaseOrder(name string) int {
	if name == reservationName {
		return 1
	}
	return 0
}

// allocationFiles lists a real session directory. A link is not one.
func allocationFiles(root, id string) ([]string, error) {
	dir := filepath.Join(root, id)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err //nolint:wrapcheck // the callers name the reservation
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err //nolint:wrapcheck // the callers name the reservation
	}
	names := make([]string, len(entries))
	for index, entry := range entries {
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", filepath.Join(dir, entry.Name()))
		}
		names[index] = entry.Name()
	}
	return names, nil
}

// unusedFile reports a file that exists before a launch begins.
func unusedFile(name string) bool {
	return name == reservationName || name == filepath.Base(paths.Launching("")) ||
		name == reservationBarrier || strings.HasPrefix(name, reservationStagedTag)
}

func rootExists(root string) bool {
	info, err := os.Stat(root)
	return err == nil && info.IsDir()
}
