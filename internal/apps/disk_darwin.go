//go:build darwin

package apps

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func availableDataBytes(path string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	return statAvailableBytes(stat.Bavail, uint64(stat.Bsize)), nil
}

func validateDataMount(string, string) error { return nil }
