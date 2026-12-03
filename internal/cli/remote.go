package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/shaul/mesh/internal/machinename"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/wake"
)

// HostDialer opens one protocol connection to an adopted host.
type HostDialer func(context.Context, HostRecord) (transport.Conn, error)

func dialHost(ctx context.Context, host HostRecord) (transport.Conn, error) {
	auth, err := transport.LocalAuthentication(host.MeshIdentity)
	if err != nil {
		return nil, fmt.Errorf("load control identity: %w", err)
	}
	return transport.Dial(ctx, host.Endpoint, transport.DialOptions{
		Auth:    auth,
		Recover: func(ctx context.Context) error { return recoverHost(ctx, host) },
	})
}

func openVerifiedHost(ctx context.Context, host HostRecord, dial HostDialer) (transport.Conn, error) {
	conn, _, err := openVerifiedHostInfo(ctx, host, dial)
	return conn, err
}

func openVerifiedHostInfo(ctx context.Context, host HostRecord, dial HostDialer) (transport.Conn, protocol.HostInfo, error) {
	conn, err := dial(ctx, host)
	if err != nil {
		if connectErr := classifyConnectError(host, endpointAddress(host), err); connectErr != nil {
			return nil, protocol.HostInfo{}, connectErr
		}
		return nil, protocol.HostInfo{}, presentError("connect to host "+HostLabel(host), err)
	}
	requestID, err := newDaemonRequestID()
	if err != nil {
		_ = conn.Close()
		return nil, protocol.HostInfo{}, err
	}
	verifyCtx, cancelVerify := context.WithTimeout(ctx, remoteConnectTimeout)
	defer cancelVerify()
	response, err := controlRequest(verifyCtx, conn, protocol.Control{Type: protocol.TypeHostInfo, RequestID: requestID})
	if err != nil {
		_ = conn.Close()
		return nil, protocol.HostInfo{}, fmt.Errorf("verify host %s: %w", HostLabel(host), err)
	}
	if response.Type == protocol.TypeError {
		_ = conn.Close()
		return nil, protocol.HostInfo{}, daemonResponseError("host identity", response.Message, response.ErrorCode)
	}
	if response.Type != protocol.TypeHostInfoResult || response.Host == nil {
		_ = conn.Close()
		return nil, protocol.HostInfo{}, fmt.Errorf("verify host %s: response is not host info", HostLabel(host))
	}
	if err := validateNameEnvelope(response); err != nil {
		_ = conn.Close()
		return nil, protocol.HostInfo{}, err
	}
	// The verify deadline bounds the host's answer. The name cache and target
	// check below are local durable work with their own lock bounds, and a busy
	// disk must not turn an answered verification into a failed connection.
	if err := rememberHostName(ctx, host, *response.Host); err != nil {
		_ = conn.Close()
		return nil, protocol.HostInfo{}, err
	}
	if err := verifyNamedTarget(ctx, host, *response.Host); err != nil {
		_ = conn.Close()
		return nil, protocol.HostInfo{}, err
	}
	rememberWakeGrant(ctx, response.Host.Wake)
	return conn, *response.Host, nil
}

type hostIdentityError struct{ label string }

func (e *hostIdentityError) Error() string { return fmt.Sprintf("host %s identity changed", e.label) }

func validateHostInfo(expected HostRecord, actual protocol.HostInfo) error {
	if actual.ID != expected.ID || actual.MeshIdentity != expected.MeshIdentity {
		return &hostIdentityError{label: HostLabel(expected)}
	}
	if actual.MachineName != "" || actual.NameRevision != 0 {
		if actual.ID != actual.MeshIdentity {
			return &hostIdentityError{label: HostLabel(expected)}
		}
		if err := machinename.ValidateClaim(expected.ID, declaredName(actual)); err != nil {
			return fmt.Errorf("host returned invalid machine name: %w", err)
		}
	}
	if actual.Wake != nil {
		if err := validateHostWake(actual); err != nil {
			return fmt.Errorf("host %s returned invalid wake permission: %w", HostLabel(expected), err)
		}
	}
	return nil
}

func validateHostWake(host protocol.HostInfo) error {
	if host.Wake.TargetID != host.ID {
		return fmt.Errorf("permission names another target")
	}
	return wake.ValidateGrant(*host.Wake, time.Now())
}

func listRemoteHost(ctx context.Context, host HostRecord, dial HostDialer, budget HostQueryBudget) ([]protocol.SessionInfo, error) {
	return listRemoteDeclaredHost(ctx, &host, dial, budget)
}

// newHostSetupContext derives the authenticated setup budget. A test replaces
// it to schedule the configured budget's expiry after real verification.
var newHostSetupContext = context.WithTimeout

func listRemoteDeclaredHost(ctx context.Context, host *HostRecord, dial HostDialer, budget HostQueryBudget) ([]protocol.SessionInfo, error) {
	setupCtx, cancelSetup := newHostSetupContext(ctx, budget.Setup)
	conn, info, err := openVerifiedHostInfo(setupCtx, *host, dial)
	setupErr := setupCtx.Err()
	cancelSetup()
	if err != nil {
		return nil, err
	}
	defer conn.Close() //nolint:errcheck // the request result is authoritative
	// Best-effort wake caching can exhaust setup after identity verification.
	if setupErr != nil {
		return nil, fmt.Errorf("set up host %s: %w", HostLabel(*host), setupErr)
	}
	host.NameVerified = info.MachineName != ""
	if host.NameVerified {
		host.MachineName, host.NameRevision = info.MachineName, info.NameRevision
	}
	requestID, err := newDaemonRequestID()
	if err != nil {
		return nil, err
	}
	queryCtx, cancelQuery := context.WithTimeout(ctx, budget.Reply)
	defer cancelQuery()
	response, err := controlRequest(queryCtx, conn, protocol.Control{Type: protocol.TypeList, RequestID: requestID, Lean: true})
	if err != nil {
		return nil, err
	}
	switch response.Type {
	case protocol.TypeListed:
		for _, listed := range response.Sessions {
			if err := validateDaemonSession(listed); err != nil {
				return nil, err
			}
			if listed.HostID != host.ID {
				return nil, fmt.Errorf("host %s listed a session for a different host", HostLabel(*host))
			}
		}
		return cloneSessionInfo(response.Sessions), nil
	case protocol.TypeError:
		return nil, daemonResponseError("session list", response.Message, response.ErrorCode)
	default:
		return nil, fmt.Errorf("host %s returned an unexpected session-list response", HostLabel(*host))
	}
}

func createRemoteSession(ctx context.Context, host HostRecord, dial HostDialer, command []string, cols, rows int) (string, error) {
	return createRemoteSessionInDirectory(ctx, host, dial, command, "", cols, rows)
}

func createRemoteSessionInDirectory(ctx context.Context, host HostRecord, dial HostDialer, command []string, cwd string, cols, rows int) (string, error) {
	conn, err := openVerifiedHost(ctx, host, dial)
	if err != nil {
		return "", err
	}
	defer conn.Close() //nolint:errcheck // one create request
	requestID, err := newDaemonRequestID()
	if err != nil {
		return "", err
	}
	createCtx, cancelCreate := context.WithTimeout(ctx, remoteCreateTimeout)
	defer cancelCreate()
	response, err := controlRequest(createCtx, conn, protocol.Control{
		Type:      protocol.TypeCreate,
		RequestID: requestID,
		Term:      clientTerm(),
		Depth:     SessionDepth() + 1,
		Command:   append([]string(nil), command...),
		Cwd:       cwd,
		Cols:      cols,
		Rows:      rows,
	})
	if err != nil {
		return "", err
	}
	return validateDaemonCreateResponse(response)
}

func controlRemoteSession(ctx context.Context, host HostRecord, dial HostDialer, sessionID, controlType, signal string) error {
	response, err := remoteSessionControl(ctx, host, dial, protocol.Control{Type: controlType, SessionID: sessionID, Signal: signal})
	if err != nil {
		return err
	}
	switch response.Type {
	case protocol.TypeOK:
		if response.SessionID != sessionID {
			return fmt.Errorf("host %s acknowledged a different session", HostLabel(host))
		}
		return nil
	case protocol.TypeError:
		return daemonResponseError(controlType+" "+sessionID, response.Message, response.ErrorCode)
	default:
		return fmt.Errorf("host %s returned an unexpected %s response", HostLabel(host), controlType)
	}
}

// remoteSessionControl sends one session request to a verified host and
// returns the reply unjudged. It fills in the request ID.
func remoteSessionControl(ctx context.Context, host HostRecord, dial HostDialer, request protocol.Control) (protocol.Control, error) {
	conn, err := openVerifiedHost(ctx, host, dial)
	if err != nil {
		return protocol.Control{}, err
	}
	defer conn.Close() //nolint:errcheck // one control request
	request.RequestID, err = newDaemonRequestID()
	if err != nil {
		return protocol.Control{}, err
	}
	return controlRequest(ctx, conn, request)
}

func logsRemoteSession(ctx context.Context, host HostRecord, dial HostDialer, sessionID string, tail int) ([]byte, error) {
	conn, err := openVerifiedHost(ctx, host, dial)
	if err != nil {
		return nil, err
	}
	defer conn.Close() //nolint:errcheck // one logs request
	requestID, err := newDaemonRequestID()
	if err != nil {
		return nil, err
	}
	response, err := controlRequest(ctx, conn, protocol.Control{
		Type:      protocol.TypeLogs,
		RequestID: requestID,
		SessionID: sessionID,
		Tail:      tail,
	})
	if err != nil {
		return nil, err
	}
	switch response.Type {
	case protocol.TypeLogged:
		if response.SessionID != sessionID {
			return nil, fmt.Errorf("host %s returned logs for a different session", HostLabel(host))
		}
		if len(response.Output) > tail {
			return nil, fmt.Errorf("host %s returned %d log bytes, want at most %d", HostLabel(host), len(response.Output), tail)
		}
		return append([]byte(nil), response.Output...), nil
	case protocol.TypeError:
		return nil, daemonResponseError("logs "+sessionID, response.Message, response.ErrorCode)
	default:
		return nil, fmt.Errorf("host %s returned an unexpected logs response", HostLabel(host))
	}
}

func inspectRemoteSession(ctx context.Context, host HostRecord, dial HostDialer, sessionID string, previewCols, previewRows int) (SessionInspection, error) {
	if ctx == nil {
		return SessionInspection{}, fmt.Errorf("inspect session on host %s with nil context", HostLabel(host))
	}
	if err := ctx.Err(); err != nil {
		return SessionInspection{}, err
	}
	id, err := session.ParseID(sessionID)
	if err != nil || id != sessionID {
		return SessionInspection{}, fmt.Errorf("inspect invalid session ID %q", sessionID)
	}
	if err := protocol.ValidateInspectDimensions(previewCols, previewRows); err != nil {
		return SessionInspection{}, err
	}
	conn, err := openVerifiedHost(ctx, host, dial)
	if err != nil {
		return SessionInspection{}, err
	}
	defer conn.Close() //nolint:errcheck // one inspect request
	requestID, err := newDaemonRequestID()
	if err != nil {
		return SessionInspection{}, err
	}
	response, err := controlRequest(ctx, conn, protocol.Control{
		Type:        protocol.TypeInspect,
		RequestID:   requestID,
		SessionID:   sessionID,
		PreviewCols: previewCols,
		PreviewRows: previewRows,
	})
	if err != nil {
		return SessionInspection{}, err
	}
	return validateInspectionResponse(host, sessionID, previewCols, previewRows, response)
}

func validateInspectionResponse(host HostRecord, sessionID string, previewCols, previewRows int, response protocol.Control) (SessionInspection, error) {
	switch response.Type {
	case protocol.TypeInspected:
		if response.SessionID != sessionID {
			return SessionInspection{}, fmt.Errorf("host %s inspected a different session", HostLabel(host))
		}
		if response.Recovery != nil {
			return savedInspection(host, sessionID, *response.Recovery)
		}
		return validatedLiveInspection(host, sessionID, previewCols, previewRows, response.Inspection)
	case protocol.TypeError:
		return SessionInspection{}, daemonResponseError("inspect "+sessionID, response.Message, response.ErrorCode)
	default:
		return SessionInspection{}, fmt.Errorf("host %s returned an unexpected inspect response", HostLabel(host))
	}
}

func validatedLiveInspection(host HostRecord, sessionID string, previewCols, previewRows int, inspection *protocol.SessionInspection) (SessionInspection, error) {
	if inspection == nil {
		return SessionInspection{}, fmt.Errorf("host %s returned no inspection for session %s", HostLabel(host), sessionID)
	}
	if err := protocol.ValidateSessionInspection(*inspection); err != nil {
		return SessionInspection{}, fmt.Errorf("host %s returned an invalid inspection for session %s: %w", HostLabel(host), sessionID, err)
	}
	if len(inspection.Preview) > previewRows {
		return SessionInspection{}, fmt.Errorf("host %s returned %d preview rows for session %s, want at most %d", HostLabel(host), len(inspection.Preview), sessionID, previewRows)
	}
	for row, line := range inspection.Preview {
		if width := ansi.StringWidth(line); width > previewCols {
			return SessionInspection{}, fmt.Errorf("host %s returned preview row %d with width %d for session %s, want at most %d", HostLabel(host), row, width, sessionID, previewCols)
		}
	}
	return inspectionFromProtocol(*inspection), nil
}

func inspectionFromProtocol(source protocol.SessionInspection) SessionInspection {
	directorySource := SessionDirectoryUnknown
	switch source.DirectorySource {
	case protocol.DirectorySourceProcess:
		directorySource = SessionDirectoryProcess
	case protocol.DirectorySourceTerminal:
		directorySource = SessionDirectoryTerminal
	}
	var lastOutputAt *time.Time
	if source.LastOutputAt != nil {
		copy := *source.LastOutputAt
		lastOutputAt = &copy
	}
	return SessionInspection{
		ObservedAt:        source.ObservedAt,
		CurrentDirectory:  source.CurrentDirectory,
		DirectorySource:   directorySource,
		ForegroundCommand: source.ForegroundCommand,
		TerminalTitle:     source.TerminalTitle,
		LastOutputAt:      lastOutputAt,
		Attached:          source.Attached,
		Preview:           append([]string(nil), source.Preview...),
		StyledPreview:     copyPreviewLines(source.StyledPreview),
		Nested:            protocol.CloneSessionIdentities(source.Nested),
	}
}

// clientTerm reports the terminal type to run the remote session under. The
// daemon is a service and has no TERM of its own, so a session inherits none
// and shell startup that branches on it silently takes the wrong path.
func clientTerm() string {
	if term := strings.TrimSpace(os.Getenv("TERM")); term != "" && term != "dumb" {
		return term
	}
	return "xterm-256color"
}
