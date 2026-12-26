//go:build linux

package worker

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/shaul/mesh/internal/session"
)

func CaptureProcessBirth(pid int) *session.ProcessBirth {
	ticks, ok := linuxProcessStartTicks(pid)
	if !ok {
		return nil
	}
	return &session.ProcessBirth{Ticks: ticks}
}

func linuxProcessStartTicks(pid int) (uint64, bool) {
	return ParseLinuxProcessStartTicks(readLinuxProcessFile(fmt.Sprintf("/proc/%d/stat", pid), linuxProcessStatLimit))
}

// ParseLinuxProcessStartTicks extracts process birth ticks from a Linux proc stat record.
func ParseLinuxProcessStartTicks(raw []byte) (uint64, bool) {
	stat := string(raw)
	end := strings.LastIndex(stat, ") ")
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(stat[end+2:])
	if len(fields) < 20 {
		return 0, false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	return ticks, err == nil && ticks > 0
}

// SessionProcessesWithBirth verifies leader birth ticks when recorded before
// enumerating Linux session and cgroup scope processes.
func SessionProcessesWithBirth(id string, leader int, birth *session.ProcessBirth) ([]int, error) {
	if birth != nil && birth.Ticks != 0 {
		if current, ok := linuxProcessStartTicks(leader); ok && current != birth.Ticks {
			return nil, fmt.Errorf("session %s: %w", id, ErrCommandGone)
		}
	}
	return SessionProcesses(id, leader)
}
