//go:build linux

package transport

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func socketPeerPID(fd int) (int, error) {
	credentials, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, fmt.Errorf("read SO_PEERCRED: %w", err)
	}
	return int(credentials.Pid), nil
}
