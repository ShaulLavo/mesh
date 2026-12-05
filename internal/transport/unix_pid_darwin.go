//go:build darwin

package transport

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func socketPeerPID(fd int) (int, error) {
	pid, err := unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	if err != nil {
		return 0, fmt.Errorf("read LOCAL_PEERPID: %w", err)
	}
	return pid, nil
}
