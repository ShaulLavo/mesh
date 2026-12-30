package worker

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/shaul/mesh/internal/sockdiag"
)

// A process that is still between two programs after these reads leaves the
// answer open.
const (
	argumentReads     = 100
	argumentReadPause = 2 * time.Millisecond
)

func hostProcesses() ([]int, error) {
	pids, err := sockdiag.DarwinListAllPIDs()
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	return pids, nil
}

// processArguments returns no arguments for a process that ended or belongs to
// another user, neither of which is one of this user's workers. It reads the
// exact vector from the kernel: ps separates arguments with spaces, which a
// directory name may contain.
func processArguments(pid int) ([]string, error) {
	raw, readErr := readSettledArguments(pid)
	if readErr == nil {
		return parseProcessArguments(raw)
	}
	info, alive, err := sockdiag.DarwinProcessBirth(pid)
	if err != nil {
		return nil, errors.Join(readErr, err)
	}
	if !alive || int(info.UID) != os.Geteuid() {
		return nil, nil
	}
	return nil, readErr
}

// readSettledArguments reads one argument vector. The kernel answers EIO while
// a process ends or replaces its program, because its memory is then neither
// the old nor the new one. That is over within a moment, and until then
// nobody can say whether the process is a worker.
func readSettledArguments(pid int) ([]byte, error) {
	for range argumentReads - 1 {
		raw, err := unix.SysctlRaw("kern.procargs2", pid)
		if !errors.Is(err, unix.EIO) {
			return raw, err //nolint:wrapcheck // ObserveWorkers names the process
		}
		time.Sleep(argumentReadPause)
	}
	return unix.SysctlRaw("kern.procargs2", pid) //nolint:wrapcheck // ObserveWorkers names the process
}

// parseProcessArguments reads the argument count, the executable's path and
// its padding, then that many terminated arguments.
func parseProcessArguments(raw []byte) ([]string, error) {
	const countSize = 4
	if len(raw) < countSize {
		return nil, fmt.Errorf("process arguments hold %d bytes", len(raw))
	}
	count := int(binary.NativeEndian.Uint32(raw))
	_, rest, found := bytes.Cut(raw[countSize:], []byte{0})
	if !found {
		return nil, errors.New("process arguments have no executable path")
	}
	rest = bytes.TrimLeft(rest, "\x00")
	args := make([]string, 0, min(count, len(rest)))
	for range count {
		argument, next, found := bytes.Cut(rest, []byte{0})
		if !found {
			break
		}
		args, rest = append(args, string(argument)), next
	}
	return args, nil
}

func processParent(pid int) int {
	info, alive, err := sockdiag.DarwinProcessBirth(pid)
	if err != nil || !alive {
		return 0
	}
	return info.PPID
}

// processDefunct is always false: the kernel gives no birth for a process that
// has ended, so it never compares equal to a command.
func processDefunct(int) bool { return false }
