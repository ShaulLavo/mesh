package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/session"
)

type RecoveryRuntime struct {
	LocalClient                     bool
	SessionsDir, HostID, Executable string
	Env                             []string
}

// commandEndGrace bounds how long a recovery waits for a command whose worker
// is gone. The command's terminal closed with the worker, and an ordinary
// command ends on that hangup, but some save their work first.
const (
	commandEndGrace = 2 * time.Second
	commandEndPoll  = 20 * time.Millisecond
)

// orphanedCommandError refuses a recovery because the command outlived its
// worker.
type orphanedCommandError struct {
	id, doubt string
	command   session.CommandProcess
}

func (e *orphanedCommandError) Error() string {
	return fmt.Sprintf("session %s may still run: %s", e.id, e.doubt)
}

// Inspect decides what a recovery may do with a session. A command that has
// just lost its worker gets a moment to end before it is refused. Nothing ends
// it here, and one that stays is still in the way.
func (r RecoveryRuntime) Inspect(ctx context.Context, id string) (recovery.Source, error) {
	source, err := r.InspectNow(ctx, id)
	var orphaned *orphanedCommandError
	if !errors.As(err, &orphaned) {
		return source, err
	}
	if err := awaitCommandEnd(ctx, orphaned.command); err != nil {
		return recovery.Source{}, fmt.Errorf("session %s: %w", id, err)
	}
	return r.InspectNow(ctx, id)
}

// awaitCommandEnd returns once command has ended or commandEndGrace has
// passed. The caller looks again to learn which. It fails only with ctx.
func awaitCommandEnd(ctx context.Context, command session.CommandProcess) error {
	grace := time.NewTimer(commandEndGrace)
	defer grace.Stop()
	poll := time.NewTicker(commandEndPoll)
	defer poll.Stop()
	for commandAlive(command) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for its command, process %d, to end: %w", command.PID, ctx.Err())
		case <-grace.C:
			return nil
		case <-poll.C:
		}
	}
	return nil
}

// InspectNow is Inspect without the wait, for callers that only report a
// session's state and ask again later.
func (r RecoveryRuntime) InspectNow(ctx context.Context, id string) (recovery.Source, error) {
	canonical, err := session.ParseID(id)
	if err != nil || canonical != id {
		return recovery.Source{}, fmt.Errorf("worker: invalid recovery session ID %q", id)
	}
	dir := filepath.Join(r.SessionsDir, id)
	if _, err := os.Lstat(paths.Forgotten(dir)); err == nil {
		return recovery.Source{}, fmt.Errorf("session %s was forgotten: %w", id, os.ErrNotExist)
	}
	if _, err := os.Lstat(paths.Launching(dir)); err == nil {
		return r.unpublished(id), nil
	}
	meta, err := ReadMeta(dir)
	if err != nil {
		return recovery.Source{}, fmt.Errorf("session %s: read recovery metadata: %w", id, err)
	}
	if !meta.HasTerminal() {
		return recovery.Source{}, fmt.Errorf("session %s has no terminal to recover: %w", id, os.ErrNotExist)
	}
	if meta.ID != id {
		return recovery.Source{}, fmt.Errorf("session %s: metadata belongs to %s", id, meta.ID)
	}
	source := recovery.Source{Reservation: meta.Reservation, ID: id, State: meta.State, Cwd: meta.Cwd, BootID: meta.BootID, RecoveredFrom: meta.RecoveredFrom, Command: meta.Command, Shell: r.shell(), Published: true}
	if saved, err := recovery.Read(dir); err == nil && saved.HostID == r.HostID && saved.SessionID == id {
		source.AgentResume = saved.AgentResume
	}
	if source.State != StateRunning && source.State != StateDetached {
		return source, nil
	}
	if endedWithItsBoot(dir, meta) {
		source.State = StateInterrupted
		return source, nil
	}
	dialer := net.Dialer{Timeout: 500 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "unix", paths.Socket(dir))
	if err == nil {
		err = r.probeRecoveryWorker(ctx, conn, id)
		_ = conn.Close()
	}
	if err == nil {
		return source, nil
	}
	if !unavailableRecoveryWorker(err) {
		return recovery.Source{}, fmt.Errorf("session %s: worker liveness is inconclusive: %w", id, err)
	}
	return withoutWorker(dir, meta, source)
}

func (r RecoveryRuntime) unpublished(id string) recovery.Source {
	source := recovery.Source{ID: id}
	if ref, reserved := ReservedAllocation(filepath.Join(r.SessionsDir, id)); reserved {
		source.Reservation, source.Unlaunched = &ref, NeverLaunched(r.SessionsDir, ref)
	}
	return source
}

// withoutWorker decides about a session whose worker refused the connection.
func withoutWorker(dir string, meta Meta, source recovery.Source) (recovery.Source, error) {
	// A refused connection alone does not show that the worker is gone, and a
	// replacement must not start beside it.
	life, doubt := ObserveWorkers().Session(dir, meta.CommandProcess())
	if life == LifeOrphaned {
		return recovery.Source{}, &orphanedCommandError{id: source.ID, doubt: doubt, command: meta.CommandProcess()}
	}
	if life != LifeGone {
		return recovery.Source{}, fmt.Errorf("session %s may still run: %s", source.ID, cmp.Or(doubt, "its worker does not answer"))
	}
	refreshed, err := ReadMeta(dir)
	if err != nil {
		return recovery.Source{}, fmt.Errorf("session %s: reread unavailable worker: %w", source.ID, err)
	}
	source.State = StateInterrupted
	if refreshed.State == StateExited {
		source.State = StateExited
	}
	return source, nil
}

// endedWithItsBoot reports a session of an earlier boot. The boot in its record
// is not enough: while its worker runs, the session is asked like any other.
func endedWithItsBoot(dir string, meta Meta) bool {
	current := BootID()
	if current == "" || meta.BootID == "" || current == meta.BootID {
		return false
	}
	life, _ := ObserveWorkers().Session(dir, meta.CommandProcess())
	return life == LifeGone
}

func (r RecoveryRuntime) probeRecoveryWorker(ctx context.Context, conn net.Conn, id string) error {
	deadline := time.Now().Add(500 * time.Millisecond)
	if until, ok := ctx.Deadline(); ok && until.Before(deadline) {
		deadline = until
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	request := protocol.Control{Type: protocol.TypeContainment, RequestID: "recovery-liveness", SessionID: id}
	if err := protocol.NewWriter(conn).WriteControlMsg(request); err != nil {
		return err
	}
	frame, err := protocol.NewReader(conn).ReadFrame()
	if err != nil {
		return err
	}
	if frame.Kind != protocol.KindControl {
		return fmt.Errorf("worker liveness reply is not a control frame")
	}
	response, err := protocol.DecodeControl(frame.Payload)
	if err != nil {
		return err
	}
	return r.validateRecoveryReply(response, id)
}

func (r RecoveryRuntime) validateRecoveryReply(response protocol.Control, id string) error {
	if response.Type == protocol.TypeError && (response.SessionID == "" || response.SessionID == id) {
		return nil
	}
	if response.Type != protocol.TypeContained || response.SessionID != id || len(response.ContainingSessions) == 0 {
		return fmt.Errorf("worker liveness reply does not identify the expected session")
	}
	if err := protocol.ValidateContainingSessions(response.ContainingSessions); err != nil {
		return err
	}
	owner := response.ContainingSessions[0]
	if owner.HostID != r.HostID || owner.SessionID != id {
		return fmt.Errorf("worker liveness reply does not identify the expected host and session")
	}
	return nil
}

func unavailableRecoveryWorker(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

func (r RecoveryRuntime) Launch(ctx context.Context, launch recovery.Launch) error {
	if launch.Reservation.Purpose != session.Recovery || launch.Reservation.ID != launch.ID {
		return &recovery.LaunchFailure{Err: fmt.Errorf("recovery: exact recovery-purpose reservation required")}
	}
	if launch.Agent != nil {
		executable, err := r.agentResumeExecutable()
		if err != nil {
			return &recovery.LaunchFailure{Err: err}
		}
		launch.Command = []string{executable, "agent-resume"}
	}
	_, err := LaunchDetached(ctx, LaunchConfig{LocalClient: r.LocalClient, SessionsDir: r.SessionsDir, HostID: r.HostID, Executable: r.Executable, Env: r.Env, Reservation: &launch.Reservation, RecoveredFrom: launch.SourceID, Command: launch.Command, Cwd: launch.Cwd, Cols: launch.Cols, Rows: launch.Rows, Term: launch.Term, Depth: launch.Depth})
	return err
}

func (r RecoveryRuntime) agentResumeExecutable() (string, error) {
	if r.Executable != "" {
		return r.Executable, nil
	}
	return os.Executable()
}

func (r RecoveryRuntime) ConfigureCommand(ctx context.Context, id string, command *recovery.Command) error {
	dialer := net.Dialer{Timeout: 500 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "unix", paths.Socket(filepath.Join(r.SessionsDir, id)))
	if err != nil {
		return fmt.Errorf("session %s: connect recovery writer: %w", id, err)
	}
	defer conn.Close() //nolint:errcheck // one bounded request; the response is authoritative
	deadline := time.Now().Add(5 * time.Second)
	if until, ok := ctx.Deadline(); ok && until.Before(deadline) {
		deadline = until
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("session %s: set recovery deadline: %w", id, err)
	}
	request := protocol.Control{Type: protocol.TypeRecoveryCommand, RequestID: "recovery-command", SessionID: id, RecoveryCommand: command, ClearRecoveryCommand: command == nil}
	if err := protocol.NewWriter(conn).WriteControlMsg(request); err != nil {
		return fmt.Errorf("session %s: configure recovery command: %w", id, err)
	}
	frame, err := protocol.NewReader(conn).ReadFrame()
	if err != nil {
		return fmt.Errorf("session %s: read recovery acknowledgement: %w", id, err)
	}
	response, err := protocol.DecodeControl(frame.Payload)
	if err != nil {
		return err
	}
	if response.Type != protocol.TypeOK || response.SessionID != id {
		return fmt.Errorf("session %s: configure recovery command: %s", id, response.Message)
	}
	return nil
}

func (r RecoveryRuntime) shell() string {
	for _, entry := range r.Env {
		if strings.HasPrefix(entry, "SHELL=") && len(entry) > len("SHELL=") {
			return strings.TrimPrefix(entry, "SHELL=")
		}
	}
	if shell := os.Getenv("SHELL"); shell != "" {
		return shell
	}
	return "/bin/sh"
}

func (r RecoveryRuntime) Reserve(ctx context.Context) (session.Reservation, error) {
	if err := ctx.Err(); err != nil {
		return session.Reservation{}, workerExecutionError("recovery_runtime.go Reserve", err)
	}
	return Reserve(r.SessionsDir, session.Recovery)
}
func (r RecoveryRuntime) Renew(ctx context.Context, ref session.Reservation) (session.Reservation, error) {
	if err := ctx.Err(); err != nil {
		return ref, workerExecutionError("recovery_runtime.go Renew", err)
	}
	return RenewRecovery(r.SessionsDir, ref)
}
