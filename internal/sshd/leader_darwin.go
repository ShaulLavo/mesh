package sshd

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// exitedStatus reads the status of an exited child without reaping it.
func exitedStatus(pid int) (int, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, fmt.Errorf("read exit status of process %d: %w", pid, err)
	}
	status := syscall.WaitStatus(info.Proc.P_xstat)
	if status.Exited() {
		return status.ExitStatus(), nil
	}
	return signalStatus(status.Signal()), nil
}
