package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/shaul/mesh/internal/session/execution"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	meshdaemon "github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/worker"
)

func (a *application) runWindow(cmd *cobra.Command, take bool, detachKey string, raw bool) error {
	if !term.IsTerminal(a.dependencies.Stdin.Fd()) || !term.IsTerminal(a.dependencies.Stdout.Fd()) {
		return errors.New("--window needs a terminal")
	}
	if len(a.dependencies.Containment(cmd.Context())) != 0 {
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Already inside a Mesh session; starting a plain shell."); err != nil {
			return err
		}
		shell := exec.CommandContext(cmd.Context(), defaultShell()) //nolint:gosec // the user's SHELL is the requested terminal command
		shell.Stdin, shell.Stdout, shell.Stderr = a.dependencies.Stdin, a.dependencies.Stdout, a.dependencies.Stderr
		if err := shell.Run(); err != nil {
			var exited *exec.ExitError
			if errors.As(err, &exited) {
				return statusError{code: exited.ExitCode()}
			}
			return fmt.Errorf("start shell: %w", err)
		}
		return nil
	}
	for {
		local, err := localPickerCatalog(cmd.Context())
		if err != nil {
			return err
		}
		rows := windowSessionRows(local.Sessions)
		if take {
			for _, row := range resumableRows(local.Sessions) {
				err := a.attachWindowSession(cmd, row.ID, detachKey, raw)
				if errors.Is(err, ErrSessionAttached) || errors.Is(err, ErrAttachDetachedUnsupported) || errors.Is(err, ErrSessionUnavailable) {
					continue
				}
				return err
			}
			return a.startWindowSession(cmd, detachKey, raw)
		}
		if !slices.ContainsFunc(rows, func(row protocol.SessionInfo) bool {
			return resumableRow(row) || row.State == worker.StateInterrupted
		}) {
			return a.startWindowSession(cmd, detachKey, raw)
		}
		if a.dependencies.WindowPicker == nil {
			return errors.New("the window prompt is unavailable; use --window --take")
		}
		hosts, err := LoadHosts()
		if err != nil {
			return err
		}
		aliases := map[string]string{local.Host.ID: HostLabel(local.Host)}
		for _, host := range hosts {
			aliases[host.ID] = HostLabel(host)
		}
		selection, err := a.dependencies.WindowPicker(cmd.Context(), WindowInput{
			Privacy:  a.privacy,
			Sessions: rows, MachineName: local.Host.MachineName, NameRevision: local.Host.NameRevision, NameVerified: local.Host.NameVerified, HostID: local.Host.ID, HostNames: aliases,
			Inspect: inspectLocalSession,
			Action: func(ctx context.Context, request PickerSessionActionRequest) error {
				return a.localPickerSessionAction(ctx, request)
			},
		})
		if err != nil {
			return err
		}
		switch {
		case selection.FullPicker && selection.SessionID == "":
			return a.runPicker(cmd, hosts, detachKey, raw)
		case selection.FullPicker:
			return a.runPickerOpen(cmd, hosts, detachKey, raw, local.Host.ID, selection.SessionID)
		case selection.New:
			return a.startWindowSession(cmd, detachKey, raw)
		case selection.SessionID != "":
			current, err := Find(selection.SessionID)
			if err != nil {
				return err
			}
			if selection.Relaunch {
				return a.relaunchSession(cmd, resolvedSession{local: &current}, detachKey, raw, selection.RecoveryAction)
			}
			err = a.attachWindowSession(cmd, current.ID, detachKey, raw)
			if errors.Is(err, ErrSessionAttached) || errors.Is(err, ErrSessionUnavailable) {
				continue
			}
			return err
		default:
			return nil
		}
	}
}

func (a *application) attachPickerSession(cmd *cobra.Command, resolved resolvedSession, takeOver bool, detachKey string, raw bool, containing []protocol.SessionIdentity) error {
	resolved.ifDetached = !takeOver
	return a.attachResolvedWithContainment(cmd, resolved, detachKey, raw, nil, containing)
}

func (a *application) relaunchSession(cmd *cobra.Command, resolved resolvedSession, detachKey string, raw bool, action recovery.Action) error {
	err := a.recoverSession(cmd, resolved, action, detachKey, raw, false)
	if errors.Is(err, errRecoveryUnsupported) && action == recovery.ActionCommand {
		return a.legacyRelaunchSession(cmd, resolved, detachKey, raw)
	}
	return err
}

func (a *application) legacyRelaunchSession(cmd *cobra.Command, resolved resolvedSession, detachKey string, raw bool) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), remoteCreateTimeout)
	defer cancel()
	rows, err := a.queryHost(ctx, resolved.host, HostQueryBudget{Setup: remoteConnectTimeout, Reply: remoteConnectTimeout})
	if err != nil {
		return err
	}
	var old *protocol.SessionInfo
	for _, row := range rows {
		if row.ID == resolved.remote.ID {
			copy := row
			old = &copy
			break
		}
	}
	if old == nil || old.State != worker.StateInterrupted {
		return fmt.Errorf("session %s on %s is no longer interrupted", resolved.remote.ID, HostLabel(*resolved.host))
	}
	cols, height := terminalSize(a.dependencies.Stdout)
	id, err := createRemoteSessionInDirectory(ctx, *resolved.host, a.dependencies.DialHost, old.Command, old.Cwd, cols, height)
	if err != nil {
		return err
	}
	if err := controlRemoteSession(ctx, *resolved.host, a.dependencies.DialControl, old.ID, protocol.TypeRemove, ""); err != nil {
		return fmt.Errorf("new session %s is running; forget old session %s: %w", id, old.ID, err)
	}
	initial := uint64(0)
	return a.attachResolved(cmd, resolvedSession{host: resolved.host, ifDetached: true, remote: protocol.SessionInfo{
		ID: id, HostID: resolved.host.ID, State: worker.StateRunning,
	}}, detachKey, raw, &initial)
}

// resumableRow reports a detached session whose worker can take a client. A row
// with an unknown reason keeps its last live state after its worker is gone.
func resumableRow(row protocol.SessionInfo) bool {
	return row.State == worker.StateDetached && row.UnknownReason == ""
}

// skippedUnknownError explains why nothing on a host can be resumed when only
// sessions of unknown state are left. It is nil without such a session.
func skippedUnknownError(where string, rows []protocol.SessionInfo) error {
	var skipped []string
	for _, row := range rows {
		if liveState(row.State) && row.UnknownReason != "" {
			skipped = append(skipped, fmt.Sprintf("session %s was skipped because its state is unknown: %s", row.ID, row.UnknownReason))
		}
	}
	if len(skipped) == 0 {
		return nil
	}
	return fmt.Errorf("no session on %s can be resumed: %s", where, strings.Join(skipped, "; "))
}

func resumableRows(rows []protocol.SessionInfo) []protocol.SessionInfo {
	return slices.DeleteFunc(windowSessionRows(rows), func(row protocol.SessionInfo) bool { return !resumableRow(row) })
}

func windowSessionRows(source []protocol.SessionInfo) []protocol.SessionInfo {
	// An exited replacement still retires its source from the compact prompt.
	known := make(map[string]bool, len(source))
	for _, row := range source {
		known[row.ID] = true
	}
	rows := make([]protocol.SessionInfo, 0, len(source))
	for _, row := range source {
		if row.State == worker.StateInterrupted && row.ReplacementID != "" && known[row.ReplacementID] {
			continue
		}
		if row.State == worker.StateDetached || row.State == worker.StateInterrupted || row.State == worker.StateRunning {
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].LastActiveAt().After(rows[j].LastActiveAt())
	})
	return rows
}

func (a *application) startWindowSession(cmd *cobra.Command, detachKey string, raw bool) error {
	if err := cmd.Context().Err(); err != nil {
		return fmt.Errorf("start window session: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("read window working directory: %w", err)
	}
	current, socket, err := a.createLocalSession(cmd, []string{defaultShell()}, cwd, false)
	if err != nil {
		return err
	}
	initial := uint64(0)
	for range 3 {
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		err = a.attachWindow(cmd, current, socket, &initial, true, detachKey, raw)
		if !errors.Is(err, ErrSessionAttached) && !errors.Is(err, ErrSessionUnavailable) {
			return err
		}
	}
	return fmt.Errorf("start window session: %w", err)
}

func (a *application) attachWindowSession(cmd *cobra.Command, id, detachKey string, raw bool) error {
	current, err := Find(id)
	if err != nil {
		return err
	}
	if current.State() == worker.StateRunning {
		return ErrSessionAttached
	}
	if current.State() != worker.StateDetached {
		return fmt.Errorf("session %s is %s", id, current.State())
	}
	return a.attachWindow(cmd, current, paths.Socket(current.Dir), nil, true, detachKey, raw)
}

func (a *application) attachWindow(cmd *cobra.Command, current Session, socket string, lastSeq *uint64, ifDetached bool, detachKey string, raw bool) error {
	opts, err := a.attachmentOptions(cmd, detachKey, raw)
	if err != nil {
		return err
	}
	opts.SocketPath, opts.LastSeq, opts.IfDetached = socket, lastSeq, ifDetached
	opts.ContainingSessions = a.dependencies.Containment(cmd.Context())
	return a.attach(cmd, attachRequest{target: resolvedSession{local: &current}, options: opts, quiet: true})
}

// checkAttachKeys refuses a wrong key before a command that attaches looks
// anything up. Every such command has the --detach-key flag.
func (a *application) checkAttachKeys(cmd *cobra.Command) error {
	detachKey := cmd.Flags().Lookup("detach-key")
	if detachKey == nil {
		return nil
	}
	// back --forget drops the binding and returns without attaching.
	if forget := cmd.Flags().Lookup("forget"); forget != nil && forget.Value.String() == "true" {
		return nil
	}
	raw, err := cmd.Flags().GetBool("raw")
	if err != nil {
		return fmt.Errorf("read the raw flag: %w", err)
	}
	_, err = a.attachmentOptions(cmd, detachKey.Value.String(), raw)
	return err
}

func (a *application) attachmentOptions(cmd *cobra.Command, detachKey string, raw bool) (AttachOptions, error) {
	key, parsedRaw, err := ParseDetachKey(detachKey)
	if err != nil {
		return AttachOptions{}, err
	}
	leave := "ctrl+^"
	if flag := cmd.Flag("leave-key"); flag != nil {
		leave = flag.Value.String()
	}
	leaveKey, disableLeave, err := ParseDetachKey(leave)
	if err != nil {
		return AttachOptions{}, fmt.Errorf("--leave-key: %w", err)
	}
	dynamicKey := key
	if detachKey == "" {
		dynamicKey = DefaultDetachKey
	}
	if !raw && !parsedRaw && !disableLeave && leaveKey == dynamicKey {
		return AttachOptions{}, errors.New("--leave-key and --detach-key must differ")
	}
	return AttachOptions{
		DetachKey: key, DetachKeyExplicit: detachKey != "", Raw: raw || parsedRaw,
		LeaveKey: leaveKey, DisableLeaveKey: disableLeave,
		In: a.dependencies.Stdin, Out: a.dependencies.Stdout,
		Stderr: a.dependencies.Stderr,
	}, nil
}

func (a *application) createLocalSession(cmd *cobra.Command, command []string, cwd string, requireDaemon bool) (Session, string, error) {
	stateDir, err := paths.StateDir()
	if err != nil {
		return Session{}, "", err
	}
	socket := meshdaemon.SocketPath(stateDir)
	cols, rows := terminalSize(a.dependencies.Stdout)
	ctx, cancel := context.WithTimeout(cmd.Context(), remoteCreateTimeout)
	id, err := CreateViaDaemon(ctx, DaemonCreateOptions{
		SocketPath: socket, Command: command, Cwd: cwd, Cols: cols, Rows: rows,
	})
	cancel()
	if errors.Is(err, ErrDaemonUnavailable) && !requireDaemon {
		current, spawnErr := Spawn(cmd.Context(), command, cwd)
		return current, paths.Socket(current.Dir), spawnErr
	}
	if err != nil {
		return Session{}, "", err
	}
	dir, err := paths.SessionDir(id)
	if err != nil {
		return Session{}, "", err
	}
	return Session{Meta: worker.Meta{ID: id, Command: command, Cwd: cwd}, Dir: dir, Liveness: LivenessAlive}, socket, nil
}

func localPickerCatalog(ctx context.Context) (HostSessions, error) {
	rows, err := localSessionRows()
	if err != nil {
		return HostSessions{}, err
	}
	stateDir, err := paths.StateDir()
	if err != nil {
		return HostSessions{}, err
	}
	host, err := localNameRecord(ctx, stateDir)
	if err != nil {
		return HostSessions{}, err
	}
	for i := range rows {
		rows[i].HostID = host.ID
	}
	return HostSessions{Local: true, Host: host, Sessions: rows}, nil
}

func inspectLocalSession(parent context.Context, request PickerInspectRequest) (SessionInspection, error) {
	if err := protocol.ValidateInspectDimensions(request.PreviewCols, request.PreviewRows); err != nil {
		return SessionInspection{}, err
	}
	id, err := protocol.NewSessionID(request.SessionID)
	if err != nil {
		return SessionInspection{}, err
	}
	dir, err := paths.SessionDir(id.String())
	if err != nil {
		return SessionInspection{}, err
	}
	current, err := Find(request.SessionID)
	if err != nil {
		return SessionInspection{}, err
	}
	if !liveState(current.State()) {
		return inspectSavedLocalSession(current)
	}
	ctx, cancel := context.WithTimeout(parent, localQueryTimeout)
	defer cancel()
	requestID, err := newDaemonRequestID()
	if err != nil {
		return SessionInspection{}, err
	}
	response, err := daemonControlRequest(ctx, paths.Socket(dir), protocol.Control{
		Type: protocol.TypeInspect, RequestID: requestID, SessionID: request.SessionID,
		PreviewCols: request.PreviewCols, PreviewRows: request.PreviewRows,
	})
	if err != nil {
		return SessionInspection{}, err
	}
	return validateInspectionResponse(HostRecord{MachineName: localHostLabel(parent)}, request.SessionID, request.PreviewCols, request.PreviewRows, response)
}

func (a *application) localPickerSessionAction(ctx context.Context, request PickerSessionActionRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := Find(request.SessionID)
	if err != nil {
		return err
	}
	switch request.Action {
	case PickerKillSession:
		return Kill(current)
	case PickerRemoveSession:
		if current.Liveness == LivenessAlive {
			return fmt.Errorf("session %s is still running; kill it before removing it", current.ID)
		}
		return forgetLocalSession(ctx, current)
	default:
		return fmt.Errorf("unknown picker session action %d", request.Action)
	}
}

func forgetLocalSession(parent context.Context, current Session) error {
	if liveness, _ := probeLiveness(current.Dir, &current.Meta, worker.ObserveWorkers); liveness == LivenessAlive {
		return fmt.Errorf("session %s is still running; kill it before removing it", current.ID)
	}
	stateDir, err := paths.StateDir()
	if err != nil {
		return err
	}
	requestID, err := newDaemonRequestID()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, remoteConnectTimeout)
	defer cancel()
	response, err := daemonControlRequest(ctx, meshdaemon.SocketPath(stateDir), protocol.Control{
		Type: protocol.TypeRemove, SessionID: current.ID, RequestID: requestID,
	})
	if err == nil {
		if response.Type == protocol.TypeOK && response.SessionID == current.ID {
			return nil
		}
		return daemonResponseError("forget "+current.ID, response.Message, response.ErrorCode)
	}
	if !errors.Is(err, ErrDaemonUnavailable) {
		return err
	}
	if execution.ProtectedSession(filepath.Dir(current.Dir), current.ID) {
		return fmt.Errorf("session %s requires its online daemon to preserve its execution receipt", current.ID)
	}
	liveness, reason := probeLiveness(current.Dir, &current.Meta, worker.ObserveWorkers)
	switch liveness {
	case LivenessAlive:
		return fmt.Errorf("session %s is still running; kill it before removing it", current.ID)
	case LivenessUnknown:
		return fmt.Errorf("session %s is kept because it may still run: %s", current.ID, cmp.Or(reason, "its worker does not answer. Run mesh kill "+current.ID+" first"))
	case LivenessGone:
	}
	return markForgotten(parent, current)
}

// markForgotten forgets an ended session while the daemon is offline.
func markForgotten(ctx context.Context, current Session) error {
	config, err := localRecoveryConfig()
	if err != nil {
		return fmt.Errorf("forget session %s: %w", current.ID, err)
	}
	release, err := recovery.HoldForForget(ctx, config.SessionsDir, current.ID)
	if err != nil {
		return fmt.Errorf("forget session %s: %w", current.ID, err)
	}
	defer release()
	if err := recovery.SettleEnded(ctx, config.SessionsDir, config.HostID, current.ID); err != nil {
		return fmt.Errorf("forget session %s: %w", current.ID, err)
	}
	// The daemon may have a durable row from before it stopped. Keep a marker
	// until reconciliation can retire the row and directory together.
	marker, err := os.OpenFile(paths.Forgotten(current.Dir), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("forget session %s: %w", current.ID, err)
	}
	if err := marker.Sync(); err != nil {
		_ = marker.Close()
		return fmt.Errorf("sync forgotten session %s: %w", current.ID, err)
	}
	if err := marker.Close(); err != nil {
		return fmt.Errorf("close forgotten session %s: %w", current.ID, err)
	}
	return nil
}
