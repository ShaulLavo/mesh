//go:build darwin

package worker

import (
	"os"

	"golang.org/x/sys/unix"
)

// pipePendingRequest is Darwin's FIONREAD, _IOR('f', 127, int), which
// x/sys/unix does not export.
const pipePendingRequest = 0x4004667f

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
