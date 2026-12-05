// Package oneshot runs request-scoped commands without a session or worker.
package oneshot

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/shaul/mesh/internal/worker"
)

// Grace is how long the group has after the first signal before SIGKILL.
const Grace = 500 * time.Millisecond

// Spec is one resolved command. Path is already resolved against the run's
// own PATH, so the daemon's PATH never decides what runs.
type Spec struct {
	Path        string
	Args        []string
	Dir         string
	Env         []string
	OutputBytes int
	Timeout     time.Duration
	ParentDeath bool
	// Observe sees each chunk even after capture fills. It runs on each
	// stream's reader and may request an immediate group stop. Copy the
	// bytes before retaining them beyond the callback.
	Observe func(stream string, chunk []byte) bool
}

// Result is what the run observed. State is the leader's own status;
// TimedOut says the deadline fired, whatever the leader then reported.
type Result struct {
	State          *os.ProcessState
	WaitErr        error
	TimedOut       bool
	Stdout, Stderr Stream
	Duration       time.Duration
}

// Run is one started command. Its single owner goroutine signals the group,
// closes both pipe readers and reaps the leader exactly once.
type Run struct {
	cmd        *exec.Cmd
	started    time.Time
	cancel     chan struct{}
	cancelOnce sync.Once
	stopNow    chan struct{}
	stopOnce   sync.Once
	done       chan struct{}
	result     Result
}

// Start launches spec in its own session and process group with stdin on
// /dev/null.
func Start(spec Spec) (*Run, error) {
	attr, err := processAttributes(spec.ParentDeath)
	if err != nil {
		return nil, err
	}
	if err := worker.ChildExitSupported(); err != nil {
		return nil, fmt.Errorf("oneshot: %w", err)
	}
	if len(spec.Args) == 0 || spec.OutputBytes < 1 || spec.Timeout <= 0 {
		return nil, errors.New("oneshot: invalid run")
	}
	if spec.ParentDeath {
		return startPinned(spec, attr)
	}
	run, streams, err := launch(spec, attr)
	if err != nil {
		return nil, err
	}
	go run.supervise(streams, spec.Timeout)
	return run, nil
}

type startResult struct {
	run *Run
	err error
}

func startPinned(spec Spec, attr *syscall.SysProcAttr) (*Run, error) {
	ready := make(chan startResult, 1)
	go func() {
		// Linux binds the death signal to the creating thread.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		run, streams, err := launch(spec, attr)
		ready <- startResult{run, err}
		if err == nil {
			run.supervise(streams, spec.Timeout-time.Since(run.StartedAt()))
		}
	}()
	result := <-ready
	return result.run, result.err
}

func launch(spec Spec, attr *syscall.SysProcAttr) (*Run, []*stream, error) {
	pipes, err := openPipes()
	if err != nil {
		return nil, nil, err
	}
	defer pipes.closeWriters()
	cmd := &exec.Cmd{Path: spec.Path, Args: spec.Args, Dir: spec.Dir, Env: spec.Env, Stdout: pipes.outWrite, Stderr: pipes.errWrite, SysProcAttr: attr}
	if err := cmd.Start(); err != nil {
		pipes.closeReaders()
		return nil, nil, fmt.Errorf("start %s: %w", spec.Args[0], err)
	}
	r := &Run{cmd: cmd, started: time.Now(), cancel: make(chan struct{}), stopNow: make(chan struct{}), done: make(chan struct{})}
	return r, []*stream{
		newStream(pipes.outRead, spec.OutputBytes, r.observer("stdout", spec.Observe)),
		newStream(pipes.errRead, spec.OutputBytes, r.observer("stderr", spec.Observe)),
	}, nil
}

func (r *Run) observer(stream string, observe func(string, []byte) bool) func([]byte) {
	if observe == nil {
		return nil
	}
	return func(chunk []byte) {
		if observe(stream, chunk) {
			r.StopNow()
		}
	}
}

// Cancel hangs the command up: the caller left, its grant ended or the
// daemon is stopping. It never waits.
func (r *Run) Cancel() { r.cancelOnce.Do(func() { close(r.cancel) }) }

// StopNow requests group termination without a grace period.
func (r *Run) StopNow() { r.stopOnce.Do(func() { close(r.stopNow) }) }

// PID is the process group leader's PID.
func (r *Run) PID() int { return r.cmd.Process.Pid }

// StartedAt is sampled immediately after Start succeeds.
func (r *Run) StartedAt() time.Time { return r.started }

// Done is closed once the group was cleaned up and the leader reaped.
func (r *Run) Done() <-chan struct{} { return r.done }

// Result is valid after Done.
func (r *Run) Result() Result { return r.result }

func (r *Run) supervise(streams []*stream, timeout time.Duration) {
	defer close(r.done)
	group := r.PID()
	exited := make(chan error, 1)
	go func() { exited <- worker.ObserveChildExit(group) }()
	for _, s := range streams {
		go s.read()
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	c := &cleanup{group: group, streams: streams, exited: exited, deadline: deadline.C, cancel: r.cancel, stopNow: r.stopNow, stopDrain: make(chan struct{}), gate: newCutGate()}
	c.run()
	r.result.TimedOut = c.timedOut
	// The unreaped leader still fences its group ID, so this reaches only the
	// command's own group: members left behind by a normal exit included.
	signalGroup(group, syscall.SIGKILL)
	for _, s := range streams {
		s.cut()
		<-s.done
	}
	r.finish(streams)
}

func (r *Run) finish(streams []*stream) {
	err := r.cmd.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = nil
	}
	r.result.State, r.result.WaitErr = r.cmd.ProcessState, err
	r.result.Stdout, r.result.Stderr = streams[0].result(), streams[1].result()
	r.result.Duration = time.Since(r.started)
}

func signalGroup(group int, sig syscall.Signal) { _ = syscall.Kill(-group, sig) }

type pipes struct {
	outRead, outWrite, errRead, errWrite *os.File
}

func openPipes() (*pipes, error) {
	p := &pipes{}
	var err error
	if p.outRead, p.outWrite, err = os.Pipe(); err != nil {
		return nil, fmt.Errorf("oneshot: open stdout pipe: %w", err)
	}
	if p.errRead, p.errWrite, err = os.Pipe(); err != nil {
		p.closeWriters()
		p.closeReaders()
		return nil, fmt.Errorf("oneshot: open stderr pipe: %w", err)
	}
	return p, nil
}

func (p *pipes) closeWriters() {
	for _, f := range []*os.File{p.outWrite, p.errWrite} {
		if f != nil {
			_ = f.Close()
		}
	}
}

func (p *pipes) closeReaders() {
	for _, f := range []*os.File{p.outRead, p.errRead} {
		if f != nil {
			_ = f.Close()
		}
	}
}
