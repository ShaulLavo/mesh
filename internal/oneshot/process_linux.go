package oneshot

import "syscall"

func processAttributes(parentDeath bool) (*syscall.SysProcAttr, error) {
	attr := &syscall.SysProcAttr{Setsid: true}
	if parentDeath {
		attr.Pdeathsig = syscall.SIGKILL
	}
	return attr, nil
}
