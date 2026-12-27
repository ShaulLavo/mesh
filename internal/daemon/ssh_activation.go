package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/shaul/mesh/internal/userscope"
	"golang.org/x/sys/unix"
)

const (
	SSHHelperCommand = "ssh-helper"
	SSHActivation    = "--activated"
)

// SSHPoolPath is separate from the old client-owned socket. An old helper
// draining during an upgrade can still unlink its own socket on exit.
func SSHPoolPath(state string) string { return filepath.Join(state, "ssh-pool.sock") }

// daemon.lock covers publication and withdrawal. A helper inherited the
// listener, so even a socket left by a dead daemon can still answer a dial.
func listenSSHPool(state string) (*ownedUnixListener, error) {
	var dir unix.Stat_t
	if err := unix.Lstat(state, &dir); err != nil {
		return nil, fmt.Errorf("inspect SSH pool directory: %w", err)
	}
	if dir.Mode&unix.S_IFMT != unix.S_IFDIR || dir.Mode&0o022 != 0 || int(dir.Uid) != os.Geteuid() {
		return nil, errors.New("SSH pool requires a directory writable only by its owner")
	}
	path := SSHPoolPath(state)
	if err := reclaimSSHPool(path); err != nil {
		return nil, err
	}
	return bindPrivateUnix(path)
}

func reclaimSSHPool(path string) error {
	var entry unix.Stat_t
	err := unix.Lstat(path, &entry)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect SSH pool socket: %w", err)
	}
	if entry.Mode&unix.S_IFMT != unix.S_IFSOCK || int(entry.Uid) != os.Geteuid() {
		return fmt.Errorf("SSH pool path %s is not this user's socket", path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove previous SSH pool socket: %w", err)
	}
	return nil
}

func activateSSHPool(ctx context.Context, state, executable string, reporter *errorReporter) func() {
	listener, err := listenSSHPool(state)
	if err != nil {
		reporter.report(err)
		return func() {}
	}
	go serveSSHPool(ctx, listener, executable, reporter)
	return func() { reporter.report(listener.Close()) }
}

// One accept loop serializes activation. While the child runs, the kernel
// queues arrivals for it. Closing the daemon's listener never waits for it.
func serveSSHPool(ctx context.Context, listener *ownedUnixListener, executable string, reporter *errorReporter) {
	// After an accept failure new clients must see the direct path, not a
	// listening socket with no reader. Close also releases queued clients.
	defer func() { _ = listener.Close() }()
	for {
		first, err := listener.AcceptUnix()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			reporter.report(fmt.Errorf("accept SSH pool connection: %w", err))
			return
		}
		child, err := startSSHHelper(executable, listener.UnixListener, first)
		_ = first.Close()
		if err != nil {
			reporter.report(err)
			continue
		}
		reapSSHHelper(ctx, child, reporter)
	}
}

// exec reads ExtraFiles via File.Fd, which would switch a UnixListener.File
// duplicate and the original listener to blocking mode. If exec fails, the
// next Accept would then block even daemon shutdown.
func activationSocket(listener *net.UnixListener) (*os.File, error) {
	raw, err := listener.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("access SSH listener: %w", err)
	}
	var fd int
	var duplicateErr error
	err = raw.Control(func(source uintptr) {
		fd, duplicateErr = unix.FcntlInt(source, unix.F_DUPFD_CLOEXEC, 0)
	})
	if err != nil || duplicateErr != nil {
		return nil, errors.Join(err, duplicateErr)
	}
	return os.NewFile(uintptr(fd), "SSH activation socket"), nil
}

func startSSHHelper(executable string, listener *net.UnixListener, first *net.UnixConn) (*exec.Cmd, error) {
	socket, err := activationSocket(listener)
	if err != nil {
		return nil, fmt.Errorf("share SSH pool listener: %w", err)
	}
	defer socket.Close() //nolint:errcheck // child gets a duplicate
	request, err := first.File()
	if err != nil {
		return nil, fmt.Errorf("share initial SSH connection: %w", err)
	}
	defer request.Close()                                              //nolint:errcheck // child gets a duplicate
	child := exec.Command(executable, SSHHelperCommand, SSHActivation) //nolint:gosec // daemon's own executable
	child.ExtraFiles = []*os.File{socket, request}
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		return nil, fmt.Errorf("start SSH helper: %w", err)
	}
	return child, nil
}

// Isolate memory pressure off the startup path. Until Wait the child's
// PID cannot be reused. Failure leaves it with its stable daemon parent.
func reapSSHHelper(ctx context.Context, child *exec.Cmd, reporter *errorReporter) {
	pid := child.Process.Pid
	scope := userscope.Scope{Unit: "mesh-ssh-helper-" + strconv.Itoa(pid) + ".scope",
		Description: "Shared mesh ssh connections", Slice: userscope.SharedSlice}
	reporter.report(userscope.PlaceChild(ctx, scope, pid))
	if err := child.Wait(); err != nil {
		reporter.report(fmt.Errorf("SSH helper exited: %w", err))
	}
}
