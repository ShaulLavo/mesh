package worker

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// workerArgumentsLimit holds a worker's flags, which come before its command.
const workerArgumentsLimit = 32 << 10

func hostProcesses() ([]int, error) {
	proc, err := os.Open("/proc")
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	defer proc.Close() //nolint:errcheck // read-only
	names, err := proc.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	pids := make([]int, 0, len(names))
	for _, name := range names {
		if pid, err := strconv.Atoi(name); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// processArguments returns no arguments for a process that ended or belongs to
// another user, neither of which is one of this user's workers.
func processArguments(pid int) ([]string, error) {
	dir := fmt.Sprintf("/proc/%d", pid)
	contents, err := readProcessArguments(dir + "/cmdline")
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return nil, nil
	}
	if errors.Is(err, fs.ErrPermission) && ownedByAnother(dir) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(contents) == 0 {
		return nil, nil
	}
	return strings.Split(string(bytes.TrimRight(contents, "\x00")), "\x00"), nil
}

func readProcessArguments(path string) ([]byte, error) {
	file, err := os.Open(path) //nolint:gosec // a fixed procfs name under a numeric PID
	if err != nil {
		return nil, err //nolint:wrapcheck // ObserveWorkers names the process
	}
	defer file.Close()                                            //nolint:errcheck // read-only
	return io.ReadAll(io.LimitReader(file, workerArgumentsLimit)) //nolint:wrapcheck // ObserveWorkers names the process
}

func ownedByAnother(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(owner.Uid) != os.Geteuid()
}

func processParent(pid int) int {
	fields := processStatus(pid)
	if len(fields) < 2 {
		return 0
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0
	}
	return parent
}

// processDefunct reports a process that has ended and only waits for its
// parent to collect it, which never happens under a parent that does not.
func processDefunct(pid int) bool {
	fields := processStatus(pid)
	return len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X")
}

// processStatus returns the fields after the process name: its state, its
// parent and the rest.
func processStatus(pid int) []string {
	stat := string(readLinuxProcessFile(fmt.Sprintf("/proc/%d/stat", pid), linuxProcessStatLimit))
	end := strings.LastIndex(stat, ") ")
	if end < 0 {
		return nil
	}
	return strings.Fields(stat[end+2:])
}
