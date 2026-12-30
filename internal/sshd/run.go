package sshd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	charmssh "charm.land/ssh"
	"github.com/creack/pty"
	"github.com/shaul/mesh/internal/terminal"
	"github.com/shaul/mesh/internal/terminfo"
	"github.com/shaul/mesh/internal/worker"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// RunRequest starts an ordinary process owned by one SSH channel.
type RunRequest struct {
	Args     []string `json:"args,omitempty"`
	Terminfo []byte   `json:"terminfo,omitempty"`
	Cwd      string   `json:"cwd,omitempty"`
	Env      []string `json:"env,omitempty"`
}

func parseRun(raw string) (RunRequest, error) {
	return ParseRunRequest([]byte(strings.TrimPrefix(raw, "run ")))
}

// ParseRunRequest validates the structured launch at the local and remote boundaries.
func ParseRunRequest(raw []byte) (RunRequest, error) {
	var request RunRequest
	if len(raw) > 256<<10 {
		return request, errors.New("SSH command exceeds 256 KiB")
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return request, fmt.Errorf("decode SSH command: %w", err)
	}
	for _, arg := range request.Args {
		if strings.ContainsRune(arg, 0) {
			return request, errors.New("SSH command contains a NUL byte")
		}
	}
	if len(request.Args) > 0 && request.Args[0] == "" {
		return request, errors.New("SSH executable is empty")
	}
	if len(request.Terminfo) > terminfo.MaximumBytes {
		return request, errors.New("SSH terminal definition is too large")
	}
	if strings.ContainsRune(request.Cwd, 0) {
		return request, errors.New("SSH working directory contains a NUL byte")
	}
	for _, value := range request.Env {
		name, _, ok := strings.Cut(value, "=")
		if !ok || name == "" || strings.ContainsRune(value, 0) {
			return request, errors.New("SSH environment requires nonempty KEY=VALUE entries without NUL bytes")
		}
	}
	return request, nil
}

// directProcess is one started command and our ends of its streams. The
// command stays unreaped until its group needs no more signals, so the group ID
// cannot pass to another process.
type directProcess struct {
	command *exec.Cmd
	master  *os.File // nil without a terminal
	input   io.WriteCloser
	outputs []processOutput
	exited  chan struct{} // closed once status and exitErr hold the leader's result
	status  int
	exitErr error
}

type processOutput struct {
	from io.ReadCloser
	to   io.Writer
}

func runProcess(channel charmssh.Session, state *windowState, request RunRequest) {
	defer channel.Close() //nolint:errcheck // the exit status was already sent
	process, err := startProcess(channel, state, request)
	if err != nil {
		finishSession(channel, 1, err)
		return
	}
	go process.awaitLeader()
	inputDone := make(chan struct{})
	go func() { defer close(inputDone); process.relayInput(channel) }()
	outputDone := make(chan struct{})
	go func() { defer close(outputDone); process.relayOutputs() }()
	process.supervise(channel, state, outputDone)
	_ = channel.Close()
	process.closeStreams()
	<-outputDone
	<-process.exited
	_ = process.command.Wait()
	<-inputDone
}

func startProcess(channel charmssh.Session, state *windowState, request RunRequest) (*directProcess, error) {
	ctx := channel.Context()
	command, err := prepareProcess(ctx, state, request)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("SSH launch canceled: %w", err)
	}
	raw := ctx.Value(channelKey{}).(gossh.Channel)
	process := &directProcess{command: command, exited: make(chan struct{})}
	if state == nil {
		return process, process.startPiped(raw)
	}
	size := state.size()
	master, err := startProcessTerminal(command, &pty.Winsize{Cols: uint16(size.Cols), Rows: uint16(size.Rows)}) //nolint:gosec // dimensions were checked at the SSH boundary
	if err != nil {
		return nil, fmt.Errorf("start SSH command: %w", err)
	}
	process.master, process.input, process.outputs = master, master, []processOutput{{master, raw}}
	return process, nil
}

func (p *directProcess) startPiped(channel gossh.Channel) error {
	input, inputErr := p.command.StdinPipe()
	stdout, stdoutErr := p.command.StdoutPipe()
	stderr, stderrErr := p.command.StderrPipe()
	// Start returns Err without launching, and then closes the pipes it holds.
	p.command.Err = errors.Join(p.command.Err, inputErr, stdoutErr, stderrErr)
	if err := p.command.Start(); err != nil {
		return fmt.Errorf("start SSH command: %w", err)
	}
	p.input, p.outputs = input, []processOutput{{stdout, channel}, {stderr, channel.Stderr()}}
	return nil
}

func startProcessTerminal(command *exec.Cmd, size *pty.Winsize) (master *os.File, err error) {
	original, slave, err := pty.Open()
	if err != nil {
		return nil, fmt.Errorf("open SSH terminal: %w", err)
	}
	defer original.Close() //nolint:errcheck // the duplicate owns the master after setup
	defer slave.Close()    //nolint:errcheck // command.Start duplicates the slave
	if err := pty.Setsize(original, size); err != nil {
		return nil, fmt.Errorf("size SSH terminal: %w", err)
	}
	fd, err := unix.FcntlInt(original.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("duplicate SSH terminal: %w", err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("set SSH terminal nonblocking: %w", err)
	}
	// NewFile registers the nonblocking descriptor with Go's poller so Close
	// can release a read while a descendant still holds the slave open.
	master = os.NewFile(uintptr(fd), original.Name())
	command.Stdin, command.Stdout, command.Stderr = slave, slave, slave
	command.SysProcAttr.Setctty = true
	if err := command.Start(); err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("start SSH terminal process: %w", err)
	}
	return master, nil
}

func prepareProcess(ctx context.Context, state *windowState, request RunRequest) (*exec.Cmd, error) {
	args := request.Args
	if len(args) == 0 {
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		args = []string{shell, "-l"}
	}
	command := exec.Command(args[0], args[1:]...) //nolint:gosec // an approved Mesh device explicitly requests this program
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("find SSH account home: %w", err)
	}
	command.Dir = home
	if request.Cwd != "" {
		command.Dir = request.Cwd
		if !filepath.IsAbs(command.Dir) {
			command.Dir = filepath.Join(home, command.Dir)
		}
	}
	directory, err := os.Stat(command.Dir) //nolint:gosec // An approved caller explicitly selects its remote working directory.
	if err != nil {
		return nil, fmt.Errorf("SSH working directory %q is unavailable: %w", command.Dir, err)
	}
	if !directory.IsDir() {
		return nil, fmt.Errorf("SSH working directory %q is not a directory", command.Dir)
	}
	command.Env = append(os.Environ(), request.Env...)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if state != nil {
		command.Env = append(command.Env, "TERM="+state.term)
		if err := terminfo.Install(ctx, state.term, request.Terminfo); err != nil {
			return nil, fmt.Errorf("install SSH terminal definition: %w", err)
		}
	}
	return command, nil
}

func (p *directProcess) awaitLeader() {
	defer close(p.exited)
	pid := p.command.Process.Pid
	if err := worker.ObserveChildExit(pid); err != nil {
		p.exitErr = fmt.Errorf("wait for SSH command: %w", err)
		return
	}
	p.status, p.exitErr = exitedStatus(pid)
}

func signalStatus(signal syscall.Signal) int { return 128 + int(signal) }

func (p *directProcess) relayInput(channel charmssh.Session) {
	_, _ = io.Copy(p.input, channel)
	if p.master == nil {
		_ = p.input.Close()
	}
}

// relayOutputs returns once every writer has closed the output. A caller that
// leaves first loses the rest, but the command can still write it.
func (p *directProcess) relayOutputs() {
	var relays sync.WaitGroup
	for _, output := range p.outputs {
		relays.Go(func() {
			_, _ = io.Copy(output.to, output.from)
			_, _ = io.Copy(io.Discard, output.from)
		})
	}
	relays.Wait()
}

func (p *directProcess) closeStreams() {
	_ = p.input.Close()
	for _, output := range p.outputs {
		_ = output.from.Close()
	}
}

// supervise returns when the leader has exited and the output has ended, or
// when the caller has left and the group got its signals. The caller gets the
// exit status as soon as the leader exits, as OpenSSH sends it.
func (p *directProcess) supervise(channel charmssh.Session, state *windowState, outputDone <-chan struct{}) {
	signals := make(chan charmssh.Signal, 16)
	channel.Signals(signals)
	defer channel.Signals(nil)
	running := p.exited
	for running != nil || outputDone != nil {
		select {
		case <-channel.Context().Done():
			_ = channel.Close()
			p.hangup()
			return
		case <-running:
			running = nil
			if p.exitErr != nil {
				finishSession(channel, 1, p.exitErr)
				p.hangup()
				return
			}
			sendExitStatus(channel, p.status)
		case <-outputDone:
			outputDone = nil
		case sig := <-signals:
			if value, ok := processSignals[sig]; ok {
				signalGroup(p.foregroundGroup(), value)
			}
		case _, open := <-windowChanges(state):
			if !open {
				state = nil
				continue
			}
			resizeProcess(p.master, state)
		}
	}
}

// sendExitStatus leaves the channel open, unlike Session.Exit.
func sendExitStatus(channel charmssh.Session, status int) {
	payload := struct{ Status uint32 }{uint32(status)} //nolint:gosec // an exit status fits in one byte
	_, _ = channel.SendRequest("exit-status", false, gossh.Marshal(&payload))
}

func resizeProcess(master *os.File, state *windowState) {
	if state == nil {
		return
	}
	size := state.size()
	raw, err := master.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(size.Cols), Row: uint16(size.Rows)}) //nolint:gosec // dimensions were checked at the SSH boundary
	})
}

func windowChanges(state *windowState) <-chan terminal.Size {
	if state == nil {
		return nil
	}
	return state.changes
}

var processSignals = map[charmssh.Signal]syscall.Signal{
	"HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "QUIT": syscall.SIGQUIT,
	"TERM": syscall.SIGTERM, "KILL": syscall.SIGKILL, "USR1": syscall.SIGUSR1, "USR2": syscall.SIGUSR2,
}

// hangupGrace is how long a group has between SIGHUP and SIGKILL.
const hangupGrace = 500 * time.Millisecond

// signalGroup is a variable so tests can see which groups a hangup signals.
var signalGroup = func(group int, signal syscall.Signal) { _ = syscall.Kill(-group, signal) }

// foregroundGroup is the terminal's foreground group while the leader runs.
// The terminal forgets it when the leader exits, and only the leader's own
// group ID stays reserved until the reap.
func (p *directProcess) foregroundGroup() int {
	leader := p.command.Process.Pid
	if p.master == nil || p.leaderExited() {
		return leader
	}
	raw, err := p.master.SyscallConn()
	if err != nil {
		return leader
	}
	var foreground int
	var ioctlErr error
	err = raw.Control(func(fd uintptr) { foreground, ioctlErr = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP) })
	if err != nil || ioctlErr != nil || foreground <= 1 {
		return leader
	}
	return foreground
}

func (p *directProcess) leaderExited() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

// hangup ends the command's group after the caller left: one SIGHUP per process
// group, then SIGKILL for whatever is left of the leader's group. An exited
// leader or closed output says nothing about the other members, so they always
// get the whole grace period. Bash exits without hanging up its background jobs
// when a second SIGHUP arrives while it handles the first. Closing the master
// here would add the kernel's own SIGHUP, so runProcess closes it afterwards.
func (p *directProcess) hangup() {
	leader := p.command.Process.Pid
	group := p.foregroundGroup()
	signalGroup(group, syscall.SIGHUP)
	if group != leader {
		signalGroup(leader, syscall.SIGHUP)
	}
	time.Sleep(hangupGrace)
	signalGroup(leader, syscall.SIGKILL)
}
