//go:build linux

package worker

import (
	"math"
	"os"

	"golang.org/x/sys/unix"
)

// pipePendingRequest is FIONREAD, which Linux names TIOCINQ.
const pipePendingRequest = unix.TIOCINQ

// pipePending reports the bytes waiting in a pipe, or zero when the pipe
// cannot say.
func pipePending(file *os.File) int {
	conn, err := file.SyscallConn()
	if err != nil {
		return 0
	}
	pending := 0
	_ = conn.Control(func(fd uintptr) { pending, _ = unix.IoctlGetInt(int(fd), pipePendingRequest) })
	return max(pending, 0)
}

// pipeReadable reports a pipe a read would not block on: bytes are queued or
// every writer has closed, so EOF is pending.
func pipeReadable(file *os.File) bool {
	conn, err := file.SyscallConn()
	if err != nil {
		return false
	}
	readable := false
	_ = conn.Control(func(fd uintptr) {
		if fd > math.MaxInt32 {
			return
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, 0)
		readable = err == nil && n > 0 && fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0
	})
	return readable
}
