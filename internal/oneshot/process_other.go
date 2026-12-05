//go:build !linux

package oneshot

import (
	"errors"
	"syscall"
)

func processAttributes(parentDeath bool) (*syscall.SysProcAttr, error) {
	if parentDeath {
		return nil, errors.New("oneshot: parent-death termination requires Linux")
	}
	return &syscall.SysProcAttr{Setsid: true}, nil
}
