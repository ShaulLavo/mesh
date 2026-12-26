package worker

import (
	"errors"
	"syscall"

	"github.com/shaul/mesh/internal/session"
)

// ErrCommandGone means no command or remaining members were found in the
// kernel session on Linux or the command group and its descendants on Darwin.
var ErrCommandGone = errors.New("command process is gone")

func (m Meta) CommandProcess() session.CommandProcess {
	if m.ProcessBirth == nil {
		return session.CommandProcess{}
	}
	return session.CommandProcess{PID: m.PID, Birth: *m.ProcessBirth}
}

// CommandGone requires positive evidence about both the command and its
// group. A shell can die while its children continue serving the route.
func CommandGone(id string, process session.CommandProcess) bool {
	pid := process.PID
	if pid <= 1 || process.Birth == (session.ProcessBirth{}) || !errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
		return false
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		current := CaptureProcessBirth(pid)
		if err != nil || current == nil || *current == process.Birth {
			return false
		}
	}
	_, err := SessionProcessesWithBirth(id, pid, &process.Birth)
	return errors.Is(err, ErrCommandGone)
}
