//go:build linux

package worker

import (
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
