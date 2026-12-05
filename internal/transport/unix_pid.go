package transport

import (
	"errors"
	"fmt"
	"net"
)

// UnixPeerPID returns the process identity recorded by the Unix socket kernel.
func UnixPeerPID(conn net.Conn) (int, error) {
	local, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, errors.New("process identity requires a Unix socket")
	}
	raw, err := local.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("inspect Unix socket: %w", err)
	}
	var pid int
	var peerErr error
	if err := raw.Control(func(fd uintptr) { pid, peerErr = socketPeerPID(int(fd)) }); err != nil {
		return 0, fmt.Errorf("inspect Unix socket credentials: %w", err)
	}
	if peerErr != nil {
		return 0, fmt.Errorf("read Unix socket peer process: %w", peerErr)
	}
	return pid, nil
}
