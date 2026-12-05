//go:build linux || darwin

package worker

import (
	"fmt"
	"net"

	"github.com/shaul/mesh/internal/transport"

	"golang.org/x/sys/unix"
)

func (w *Worker) validateAgentCaller(conn net.Conn, pid int) error {
	peerPID, err := transport.UnixPeerPID(conn)
	if err != nil || pid <= 0 || peerPID != pid {
		return fmt.Errorf("worker: agent helper does not match the local socket peer")
	}
	location, ok := containingSessionWorkerFromAncestors(pid, readAncestorProcess)
	if !ok || location.SessionID != w.cfg.ID || location.Dir != w.cfg.Dir {
		return fmt.Errorf("worker: agent helper is not inside this worker")
	}
	if w.pty == nil {
		return fmt.Errorf("worker: agent helper has no foreground terminal")
	}
	group, err := unix.Getpgid(pid)
	if err != nil || group <= 0 || group != foregroundProcessGroupID(int(w.pty.Fd())) {
		return fmt.Errorf("worker: automatic capture requires the foreground agent; use a separate Mesh session for background agents")
	}
	return nil
}

func validateAgentHookCaller(conn net.Conn, agentPID int) error {
	peerPID, err := transport.UnixPeerPID(conn)
	if err != nil || !hookFromAgent(peerPID, agentPID, readAncestorProcess) {
		return fmt.Errorf("worker: hook does not come from the registered agent process")
	}
	return nil
}
