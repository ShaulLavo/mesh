package worker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/shaul/mesh/internal/session"
)

// SessionLife is what the kernel shows of one session's processes.
type SessionLife uint8

const (
	// LifeUnknown means the host's processes could not all be read.
	LifeUnknown SessionLife = iota
	// LifeRunning means the session's worker runs.
	LifeRunning
	// LifeFinishing means the worker still runs but its command has ended, as
	// it does while a worker writes the last of its records.
	LifeFinishing
	// LifeOrphaned means the worker is gone and its command outlived it.
	LifeOrphaned
	// LifeGone means neither the worker nor its command runs.
	LifeGone
)

type runningWorker struct {
	pid int
	dir string
}

// WorkerTable is one observation of the session workers running on this host.
// It is the only thing that shows a session is over. A session's own record
// can be damaged, and a refused socket is no proof either: macOS also refuses
// a connection when a living worker's queue is full. A worker's arguments name
// its session and directory, and only the kernel can take them away.
type WorkerTable struct {
	workers map[string][]runningWorker
	err     error
}

// ObserveWorkers reads the arguments of every process on the host.
func ObserveWorkers() WorkerTable {
	pids, err := hostProcesses()
	if err != nil {
		return WorkerTable{err: err}
	}
	table := WorkerTable{workers: make(map[string][]runningWorker)}
	for _, pid := range pids {
		args, err := processArguments(pid)
		if err != nil {
			// Workers already found still count; only absence is in doubt.
			table.err = fmt.Errorf("read the arguments of process %d: %w", pid, err)
			continue
		}
		table.add(pid, args)
	}
	return table
}

func (t WorkerTable) add(pid int, args []string) {
	id := SessionIDFromWorkerArgs(args)
	if id == "" {
		return
	}
	// A worker whose directory cannot be told counts for every session with
	// its ID.
	location, _ := sessionWorkerLocationFromArgs(args)
	t.workers[id] = append(t.workers[id], runningWorker{pid: pid, dir: location.Dir})
}

// Session decides whether the session in dir is over. It takes nothing from
// the session's record except command, which can only speak against an end.
// The reason says what is in the way when neither an end nor a working worker
// can be shown.
func (t WorkerTable) Session(dir string, command session.CommandProcess) (SessionLife, string) {
	finishing := false
	for _, worker := range t.workers[filepath.Base(dir)] {
		if !sameSessionDir(worker.dir, dir) {
			continue
		}
		if !commandEnded(worker.pid) {
			return LifeRunning, ""
		}
		// This may also be the worker's own child, which carries the worker's
		// arguments until it runs the command. The worker itself decides.
		finishing = true
	}
	if finishing {
		return LifeFinishing, ""
	}
	if t.err != nil {
		return LifeUnknown, fmt.Sprintf("the processes of this host could not be read (%v). Try again in a moment", t.err)
	}
	if commandAlive(command) {
		return LifeOrphaned, fmt.Sprintf("its worker is gone but its command still runs as process %d. End that process first", command.PID)
	}
	return LifeGone, ""
}

// sameSessionDir compares the directories that hold two session directories
// of one name, because a session directory itself may already be gone.
func sameSessionDir(a, b string) bool {
	if a == "" || a == b {
		return true
	}
	left, err := os.Stat(filepath.Dir(a))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	right, err := os.Stat(filepath.Dir(b))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return os.SameFile(left, right)
}

// commandEnded reports a worker without a child. The command is the only
// child a worker keeps, and it reaps the command before it records the exit.
func commandEnded(worker int) bool {
	pids, err := hostProcesses()
	if err != nil {
		return false
	}
	for _, pid := range pids {
		if processParent(pid) == worker {
			return false
		}
	}
	return true
}

func commandAlive(command session.CommandProcess) bool {
	if command.PID <= 1 || command.Birth == (session.ProcessBirth{}) {
		return false
	}
	current := CaptureProcessBirth(command.PID)
	return current != nil && *current == command.Birth && !processDefunct(command.PID)
}
