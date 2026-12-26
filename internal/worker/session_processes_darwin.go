//go:build darwin

package worker

import (
	"fmt"

	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/sockdiag"
)

func CaptureProcessBirth(pid int) *session.ProcessBirth {
	info, alive, err := sockdiag.DarwinProcessBirth(pid)
	if err != nil || !alive || (info.StartSec == 0 && info.StartUsec == 0) {
		return nil
	}
	return &session.ProcessBirth{Sec: info.StartSec, Usec: info.StartUsec}
}

// SessionProcessesWithBirth resolves the exact managed worker process tree on
// Darwin using kernel process birth evidence via libproc.
func SessionProcessesWithBirth(id string, leader int, birth *session.ProcessBirth) ([]int, error) {
	if leader <= 1 {
		return nil, fmt.Errorf("session %s: invalid command process %d", id, leader)
	}
	if birth == nil || (birth.Sec == 0 && birth.Usec == 0) {
		return nil, fmt.Errorf("session %s: %w", id, sockdiag.ErrIncompleteObservation)
	}
	pids, alive, err := sockdiag.DarwinSessionProcesses(leader, birth.Sec, birth.Usec)
	if err != nil {
		return nil, fmt.Errorf("session %s: %w", id, err)
	}
	if !alive || len(pids) == 0 {
		return nil, fmt.Errorf("session %s: %w", id, ErrCommandGone)
	}
	return pids, nil
}

// SessionProcesses requires birth evidence on Darwin; without birth evidence
// attribution fails closed.
func SessionProcesses(id string, leader int) ([]int, error) {
	return SessionProcessesWithBirth(id, leader, nil)
}
