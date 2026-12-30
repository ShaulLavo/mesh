package sshd

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// childExit is the siginfo_t that waitid fills on 64-bit Linux.
// unix.Siginfo keeps the status in its unnamed padding.
type childExit struct {
	_      [2]int32
	code   int32
	_      [3]int32
	status int32
	_      [100]byte
}

// The si_code of a child that called exit; any other code names a signal.
const childExited = 1

// exitedStatus reads the status of an exited child without reaping it.
func exitedStatus(pid int) (int, error) {
	var info childExit
	for {
		err := unix.Waitid(unix.P_PID, pid, (*unix.Siginfo)(unsafe.Pointer(&info)), unix.WEXITED|unix.WNOWAIT|unix.WNOHANG, nil) //nolint:gosec // both types have the 128-byte kernel layout
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("read exit status of process %d: %w", pid, err)
		}
		break
	}
	if info.code == childExited {
		return int(info.status), nil
	}
	return signalStatus(syscall.Signal(info.status)), nil
}
