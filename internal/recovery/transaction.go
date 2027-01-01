package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/shaul/mesh/internal/agentresume"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/session/execution"
)

type Action string

const (
	ActionDefault Action = ""
	ActionShell   Action = "shell"
	ActionCommand Action = "command"
	ActionAgent   Action = "agent"
)

const (
	phaseReserved   = "reserved"
	phaseDispatched = "dispatched"
	// phaseComplete means the replacement ran. For an agent it also means that
	// the replacement confirmed the conversation, unless the claim says Ended.
	phaseComplete = "complete"
)

var ErrUncertain = errors.New("recovery: replacement launch is uncertain; retry to reconcile its reserved session")

// Source contains process facts supplied by the worker adapter, never inferred
// from a PID that another process could have reused.
type Source struct {
	Reservation                                  *session.Reservation
	AgentResume                                  *agentresume.Receipt
	ID, State, Cwd, BootID, RecoveredFrom, Shell string
	Command                                      []string
	Published                                    bool
	// Unlaunched marks an unpublished reservation that never started a worker.
	Unlaunched bool
}

type Runtime interface {
	Reserve(context.Context) (session.Reservation, error)
	Renew(context.Context, session.Reservation) (session.Reservation, error)
	Inspect(context.Context, string) (Source, error)
	Launch(context.Context, Launch) error
	ConfigureCommand(context.Context, string, *Command) error
}

type Config struct {
	SessionsDir string
	HostID      string
	BootID      string
	Runtime     Runtime
}

type Request struct {
	SessionID  string
	Action     Action
	Cols, Rows int
	Term       string
	Depth      int
	// RequireInterrupted refuses a source that is still running or
	// detached, for any action, under the source's recovery lock. A caller
	// that never attaches (mesh mcp) uses it so it never takes a live
	// session; a retry that finds its recorded replacement still succeeds.
	RequireInterrupted bool
}

type Launch struct {
	Reservation  session.Reservation `json:"reservation"`
	Agent        *agentresume.Recipe `json:"agent,omitempty"`
	ID, SourceID string
	Command      []string
	Cwd          string
	Cols, Rows   int
	Term         string
	Depth        int
}

// ErrSourceLive reports a recovery that requires an interrupted source and
// found it still running.
var ErrSourceLive = errors.New("recovery: the session is still running; only an interrupted session can be recovered")

type Result struct {
	AgentStatus   string  `json:"agentStatus,omitempty"`
	SessionID     string  `json:"sessionId,omitempty"`
	RecoveredFrom string  `json:"recoveredFrom,omitempty"`
	Cwd           string  `json:"cwd,omitempty"`
	OriginalCwd   string  `json:"originalCwd,omitempty"`
	Remote        *Target `json:"remote,omitempty"`
	Existing      bool    `json:"existing,omitempty"`
	State         string  `json:"state,omitempty"`
}

// LaunchFailure means no worker could start the command. This includes a
// worker stopped before it received permission to run.
// Every other launch error retains a dispatched reservation for reconciliation.
type LaunchFailure struct{ Err error }

func (e *LaunchFailure) Error() string { return e.Err.Error() }
func (e *LaunchFailure) Unwrap() error { return e.Err }

type intent struct {
	Version        int    `json:"version"`
	HostID         string `json:"hostId"`
	SourceID       string `json:"sourceId"`
	Action         Action `json:"action"`
	Phase          string `json:"phase"`
	Launch         Launch `json:"launch"`
	OriginalCwd    string `json:"originalCwd,omitempty"`
	DispatchBootID string `json:"dispatchBootId,omitempty"`
	// Ended means Forget completed this claim, so completion alone does not
	// show that an agent confirmed its conversation.
	Ended bool `json:"ended,omitempty"`
}

// Recover serializes all callers for a source, retains its checkpoint, and
// reconciles the exact reserved replacement after a dropped reply or crash.
func Recover(ctx context.Context, cfg Config, request Request) (Result, error) {
	if err := validateOperation(cfg, request.SessionID); err != nil {
		return Result{}, err
	}
	if request.Action != ActionDefault && request.Action != ActionShell && request.Action != ActionCommand && request.Action != ActionAgent {
		return Result{}, fmt.Errorf("recovery: invalid action %q", request.Action)
	}
	if !validField(request.Term) {
		return Result{}, errors.New("recovery: invalid terminal type")
	}
	dir := filepath.Join(cfg.SessionsDir, request.SessionID)
	unlock, err := lockSource(ctx, dir)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	source, err := cfg.Runtime.Inspect(ctx, request.SessionID)
	if err != nil {
		return Result{}, recoveryBoundaryError("transaction.go Recover", err)
	}
	live := liveSource(source)
	if live && request.RequireInterrupted {
		return Result{}, fmt.Errorf("session %s is %s: %w", source.ID, source.State, ErrSourceLive)
	}
	if live && request.Action != ActionAgent {
		return Result{SessionID: source.ID, Cwd: source.Cwd, Existing: true, State: source.State}, nil
	}
	record, err := recoveryRecord(cfg, dir, source, request.Action)
	if err != nil {
		return Result{}, err
	}
	if request.Action == ActionAgent && record.Agent != nil && record.Agent.Lifecycle != agentresume.Closed && liveSource(source) {
		return Result{SessionID: source.ID, Cwd: source.Cwd, Existing: true, State: source.State}, nil
	}
	claim, err := recoveryClaim(ctx, cfg, dir, record, request)
	if err != nil {
		return Result{}, err
	}
	choice := retryChoice{source, record, request}
	previous, err := readIntentNamed(dir, cfg.HostID, request.SessionID, claim)
	if err == nil {
		return resumeIntent(ctx, cfg, dir, previous, &choice)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Result{}, err
	}
	return reserveReplacement(ctx, cfg, dir, choice)
}

func reserveReplacement(ctx context.Context, cfg Config, dir string, choice retryChoice) (Result, error) {
	source, record, request := choice.source, choice.record, choice.request
	if !source.Published {
		return Result{}, fmt.Errorf("session %s: %w", request.SessionID, ErrUncertain)
	}
	if later, err := continuation(ctx, cfg, source, "", conversationToResume(record, request)); err != nil || later != nil {
		return resultOrZero(later), err
	}
	if record.Remote != nil && request.Action == ActionDefault {
		return Result{RecoveredFrom: source.ID, Remote: record.Remote}, nil
	}
	launch, originalCwd, err := chooseLaunch(source, record, request)
	if err != nil {
		return Result{}, err
	}
	ref, err := cfg.Runtime.Reserve(ctx)
	if err != nil {
		return Result{}, recoveryBoundaryError("transaction.go reserveReplacement", err)
	}
	if err := ref.Validate(); err != nil {
		return Result{}, recoveryBoundaryError("transaction.go reserveReplacement", err)
	}
	if ref.Purpose != session.Recovery {
		return Result{}, ErrUncertain
	}
	launch.ID = ref.ID
	launch.Reservation = ref
	next := intent{Version: 1, HostID: cfg.HostID, SourceID: source.ID, Action: request.Action, Phase: phaseReserved, Launch: launch, OriginalCwd: originalCwd}
	if err := writeLineage(cfg, source, ref.ID); err != nil {
		return Result{}, err
	}
	if err := writeAgentReference(cfg.SessionsDir, next); err != nil {
		return Result{}, err
	}
	if err := writeTransaction(dir, intentName(next), next); err != nil {
		return Result{}, err
	}
	return resumeIntent(ctx, cfg, dir, next, nil)
}

func recoveryRecord(cfg Config, dir string, source Source, action Action) (Record, error) {
	record, err := ReadSaved(dir, cfg.HostID, source.ID, fallbackRecord(cfg.HostID, source))
	if err != nil && action == ActionShell {
		return fallbackRecord(cfg.HostID, source), nil
	}
	if err != nil {
		return Record{}, err
	}
	if record.Agent == nil && record.Remote == nil && source.RecoveredFrom != "" && (action == ActionDefault || action == ActionAgent) {
		pending, err := readAgentIntent(cfg.SessionsDir, cfg.HostID, source.RecoveredFrom, source.ID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return Record{}, err
		}
		if err == nil {
			record.Agent = pendingLaunchRecipe(pending)
		}
	}
	if action == ActionAgent && record.Agent == nil {
		return Record{}, fmt.Errorf("recovery: no registered agent conversation was saved")
	}
	return record, nil
}

type retryChoice struct {
	source  Source
	record  Record
	request Request
}

func resumeIntent(ctx context.Context, cfg Config, dir string, saved intent, retry *retryChoice) (Result, error) {
	replacement, inspectErr := cfg.Runtime.Inspect(ctx, saved.Launch.ID)
	if inspectErr == nil && replacement.Published {
		if !matchesReplacement(saved, replacement) {
			return Result{}, fmt.Errorf("recovery: replacement %s belongs to a different source", saved.Launch.ID)
		}
		return reconcileReplacement(dir, saved, true, replacement)
	}
	if inspectErr != nil && !errors.Is(inspectErr, os.ErrNotExist) {
		return Result{}, recoveryBoundaryError("transaction.go resumeIntent", inspectErr)
	}
	if inspectErr != nil && saved.Phase == phaseComplete {
		return reserveReplacement(ctx, cfg, dir, *retry)
	}
	var err error
	saved, err = renewRecoveryIntent(ctx, cfg, dir, saved)
	if err != nil {
		return Result{}, err
	}
	if saved.Phase != phaseReserved {
		return Result{}, fmt.Errorf("session %s reserved replacement %s: %w", saved.SourceID, saved.Launch.ID, ErrUncertain)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, recoveryBoundaryError("transaction.go resumeIntent", err)
	}
	if retry == nil {
		return dispatchIntent(ctx, cfg, dir, saved, nil)
	}
	if later, err := continuation(ctx, cfg, retry.source, saved.Launch.ID, saved.Launch.Agent); err != nil || later != nil {
		return resultOrZero(later), err
	}
	return dispatchIntent(ctx, cfg, dir, saved, retry)
}

func dispatchIntent(ctx context.Context, cfg Config, dir string, saved intent, retry *retryChoice) (Result, error) {
	// Only a reservation safe to dispatch can take new arguments. Agent plans stay frozen.
	if retry != nil && saved.Launch.Agent == nil {
		if !retry.source.Published {
			return Result{}, fmt.Errorf("session %s: %w", saved.SourceID, ErrUncertain)
		}
		if retry.request.Action == ActionDefault && retry.record.Remote != nil {
			return Result{RecoveredFrom: saved.SourceID, Remote: retry.record.Remote}, nil
		}
		launch, cwd, err := chooseLaunch(retry.source, retry.record, retry.request)
		if err != nil {
			return Result{}, err
		}
		launch.ID, launch.Reservation = saved.Launch.ID, saved.Launch.Reservation
		saved.Action, saved.Launch, saved.OriginalCwd = retry.request.Action, launch, cwd
	}
	saved.Phase = phaseDispatched
	saved.DispatchBootID = cfg.BootID
	if err := writeTransaction(dir, intentName(saved), saved); err != nil {
		return Result{}, err
	}
	if err := cfg.Runtime.Launch(ctx, saved.Launch); err != nil {
		return Result{}, retainLaunchFailure(dir, saved, err)
	}
	replacement, err := cfg.Runtime.Inspect(ctx, saved.Launch.ID)
	if err != nil || !replacement.Published || !matchesReplacement(saved, replacement) {
		return Result{}, fmt.Errorf("session %s reserved replacement %s: %w", saved.SourceID, saved.Launch.ID, ErrUncertain)
	}
	return reconcileReplacement(dir, saved, false, replacement)
}

func reconcileReplacement(dir string, saved intent, existing bool, replacement Source) (Result, error) {
	if saved.Launch.Agent == nil {
		return completeIntent(dir, saved, existing, replacement.State)
	}
	if confirmedAgent(saved, replacement.AgentResume) {
		result, err := completeIntent(dir, saved, existing, replacement.State)
		result.AgentStatus = "verified"
		return result, err
	}
	return Result{SessionID: saved.Launch.ID, RecoveredFrom: saved.SourceID, Cwd: saved.Launch.Cwd,
		Existing: existing, State: replacement.State, AgentStatus: "unverified"}, nil
}

func confirmedAgent(saved intent, receipt *agentresume.Receipt) bool {
	return saved.Phase == phaseComplete && !saved.Ended || matchesAgentReceipt(saved, receipt)
}

func matchesAgentReceipt(saved intent, receipt *agentresume.Receipt) bool {
	if receipt == nil || agentresume.ValidateReceipt(*receipt) != nil {
		return false
	}
	expected := saved.Launch.Agent
	return receipt.SourceSessionID == saved.SourceID && receipt.Provider == expected.Provider && receipt.ConversationID == expected.ConversationID
}

func retainLaunchFailure(dir string, saved intent, err error) error {
	var failed *LaunchFailure
	if !errors.As(err, &failed) {
		return fmt.Errorf("session %s replacement %s: %w: %v", saved.SourceID, saved.Launch.ID, ErrUncertain, err)
	}
	saved.Phase = phaseReserved
	if writeErr := writeTransaction(dir, intentName(saved), saved); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	return fmt.Errorf("session %s replacement %s: %w", saved.SourceID, saved.Launch.ID, err)
}

func completeIntent(dir string, saved intent, existing bool, state string) (Result, error) {
	if saved.Phase != phaseComplete {
		saved.Phase = phaseComplete
		if err := writeTransaction(dir, intentName(saved), saved); err != nil {
			return Result{}, err
		}
	}
	return Result{SessionID: saved.Launch.ID, RecoveredFrom: saved.SourceID, Cwd: saved.Launch.Cwd, OriginalCwd: saved.OriginalCwd, Existing: existing, State: state}, nil
}

// conversationToResume is nil when the request starts a shell or a command.
func conversationToResume(record Record, request Request) *agentresume.Recipe {
	if request.Action == ActionAgent || request.Action == ActionDefault && record.Agent != nil && record.Agent.Lifecycle != agentresume.Closed {
		return record.Agent
	}
	return nil
}

func chooseLaunch(source Source, record Record, request Request) (Launch, string, error) {
	launch := Launch{SourceID: source.ID, Cols: request.Cols, Rows: request.Rows, Term: request.Term, Depth: request.Depth}
	if request.Action == ActionAgent || conversationToResume(record, request) != nil {
		return chooseAgentLaunch(launch, record.Agent)
	}
	if request.Action == ActionCommand {
		command := Command{Argv: source.Command, Cwd: source.Cwd}
		if record.Restart != nil {
			command = *record.Restart
		}
		if err := ValidateCommand(&command); err != nil {
			return Launch{}, "", err
		}
		if err := requireDirectory(command.Cwd); err != nil {
			return Launch{}, "", err
		}
		launch.Command, launch.Cwd = append([]string(nil), command.Argv...), command.Cwd
		return launch, "", nil
	}
	shell := record.Shell
	if shell == "" {
		shell = source.Shell
	}
	if shell == "" {
		shell = "/bin/sh"
	}
	launch.Command = []string{shell}
	cwd := record.ShellDirectory
	if cwd == "" {
		cwd = source.Cwd
	}
	actual, err := nearestDirectory(cwd)
	if err != nil {
		return Launch{}, "", err
	}
	launch.Cwd = actual
	if actual == cwd {
		return launch, "", nil
	}
	return launch, cwd, nil
}

func requireDirectory(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("recovery: working directory %q must be absolute", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("recovery: working directory %s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("recovery: working directory %s is not a directory", path)
	}
	return nil
}

func nearestDirectory(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("recovery: working directory %q must be absolute", path)
	}
	for {
		err := requireDirectory(path)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", err
		}
		path = parent
	}
}

func fallbackRecord(hostID string, source Source) Record {
	return Record{Version: 1, HostID: hostID, SessionID: source.ID, Shell: source.Shell, ShellDirectory: source.Cwd, DirectorySource: DirectorySource("launch"), Command: source.Command}
}

// ReadSaved overlays an explicit recipe without giving another writer ownership
// of the worker's checkpoint. A missing checkpoint preserves legacy launch data.
func ReadSaved(dir, hostID, sessionID string, fallback Record) (Record, error) {
	record, err := Read(dir)
	if errors.Is(err, os.ErrNotExist) {
		record, err = fallback, nil
	}
	if err != nil {
		return Record{}, err
	}
	if record.HostID != hostID || record.SessionID != sessionID {
		return Record{}, fmt.Errorf("recovery: checkpoint owner does not match %s/%s", hostID, sessionID)
	}
	var recipe struct {
		Command *Command `json:"command"`
	}
	err = readTransaction(filepath.Join(dir, "recovery-command.json"), &recipe)
	if errors.Is(err, os.ErrNotExist) {
		return record, nil
	}
	if err != nil {
		return Record{}, err
	}
	if recipe.Command != nil {
		if err := ValidateCommand(recipe.Command); err != nil {
			return Record{}, err
		}
	}
	record.Restart = recipe.Command
	return record, nil
}

func ConfigureCommand(ctx context.Context, cfg Config, id string, command *Command) error {
	if err := validateOperation(cfg, id); err != nil {
		return err
	}
	if command != nil {
		if err := ValidateCommand(command); err != nil {
			return err
		}
	}
	dir := filepath.Join(cfg.SessionsDir, id)
	unlock, err := lockSource(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	source, err := cfg.Runtime.Inspect(ctx, id)
	if err != nil {
		return err
	}
	if liveSource(source) {
		return cfg.Runtime.ConfigureCommand(ctx, id, command)
	}
	return writeTransaction(dir, "recovery-command.json", struct {
		Command *Command `json:"command"`
	}{command})
}

func ReplacementID(dir, hostID, id string) (string, error) {
	standard, standardErr := replacementForClaim(dir, hostID, id, ordinaryClaim)
	record, err := Read(dir)
	if err != nil || record.HostID != hostID || record.SessionID != id {
		return standard, standardErr
	}
	if record.Agent == nil && record.Remote == nil {
		record.Agent, err = pendingReplacementRecipe(dir, hostID, id)
		if err != nil {
			return "", err
		}
	}
	if record.Agent == nil {
		return standard, standardErr
	}
	if record.Agent.Lifecycle == agentresume.Closed && (standard != "" || standardErr != nil) {
		return standard, standardErr
	}
	agent, err := replacementForClaim(dir, hostID, id, agentIntentName(record.Agent.InvocationToken))
	if err != nil {
		return "", err
	}
	if agent == "" || standard != "" && sessionRemoved(filepath.Dir(dir), agent) {
		return standard, standardErr
	}
	return agent, nil
}

func replacementForClaim(dir, hostID, id, claim string) (string, error) {
	saved, err := readIntentNamed(dir, hostID, id, claim)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return saved.Launch.ID, nil
}

func validateOperation(cfg Config, id string) error {
	canonical, err := session.ParseID(id)
	if err != nil || canonical != id {
		return fmt.Errorf("recovery: invalid session ID %q", id)
	}
	if cfg.SessionsDir == "" || cfg.HostID == "" || cfg.Runtime == nil {
		return errors.New("recovery: incomplete host runtime configuration")
	}
	return nil
}

func readIntent(dir, hostID, id string) (intent, error) {
	return readIntentNamed(dir, hostID, id, ordinaryClaim)
}

func readIntentNamed(dir, hostID, id, name string) (intent, error) {
	var saved intent
	if err := readTransaction(filepath.Join(dir, name), &saved); err != nil {
		return intent{}, err
	}
	if saved.Version != 1 || saved.HostID != hostID || saved.SourceID != id || saved.Launch.SourceID != id {
		return intent{}, fmt.Errorf("recovery: invalid recovery intent for %s/%s", hostID, id)
	}
	canonical, err := session.ParseID(saved.Launch.ID)
	if err != nil || canonical != saved.Launch.ID || canonical == id {
		return intent{}, fmt.Errorf("recovery: invalid replacement ID %q", saved.Launch.ID)
	}
	if err := saved.Launch.Reservation.Validate(); err != nil {
		return intent{}, recoveryBoundaryError("transaction.go readIntentNamed", err)
	}
	if saved.Launch.Reservation.ID != saved.Launch.ID || saved.Launch.Reservation.Purpose != session.Recovery {
		return intent{}, ErrUncertain
	}
	if saved.Phase != phaseReserved && saved.Phase != phaseDispatched && saved.Phase != phaseComplete {
		return intent{}, fmt.Errorf("recovery: invalid transaction phase %q", saved.Phase)
	}
	if err := ValidateCommand(&Command{Argv: saved.Launch.Command, Cwd: saved.Launch.Cwd}); err != nil {
		return intent{}, err
	}
	if saved.Launch.Agent != nil {
		if err := agentresume.ValidateRecipe(*saved.Launch.Agent); err != nil {
			return intent{}, fmt.Errorf("recovery: invalid saved agent launch: %w", err)
		}
	}
	if name != intentName(saved) {
		return intent{}, fmt.Errorf("recovery: intent claim does not match the saved invocation")
	}
	return saved, nil
}

const lockName = "recovery.lock"

func lockSource(ctx context.Context, dir string) (func(), error) {
	path := filepath.Join(dir, lockName)
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("recovery: acquire source lock: %w", err)
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // fixed lock name inside a canonical host-local session directory
		if err != nil {
			return nil, fmt.Errorf("recovery: open source lock: %w", err)
		}
		if err := waitSourceLock(ctx, file); err != nil {
			_ = file.Close()
			return nil, err
		}
		current, err := sourceLockCurrent(file, path)
		if err != nil {
			releaseSourceLock(file)
			return nil, err
		}
		if !current {
			// Failed cleanup can unlink an inode while recovery waits on it.
			// Rejoin the pathname before touching the source.
			releaseSourceLock(file)
			continue
		}
		return func() { releaseSourceLock(file) }, nil
	}
}

func waitSourceLock(ctx context.Context, file *os.File) error {
	for {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return fmt.Errorf("recovery: lock source: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("recovery: wait for source lock: %w", ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func sourceLockCurrent(file *os.File, path string) (bool, error) {
	locked, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("recovery: inspect source lock descriptor: %w", err)
	}
	current, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("recovery: inspect source lock path: %w", err)
	}
	return os.SameFile(locked, current), nil
}

func releaseSourceLock(file *os.File) {
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
	_ = file.Close()
}

func readTransaction(path string, value any) error {
	file, err := os.Open(path) //nolint:gosec // callers supply fixed transaction names inside a validated session directory
	if err != nil {
		return err
	}
	defer file.Close() //nolint:errcheck // read-only handle; the read result carries the operation error
	data, err := io.ReadAll(io.LimitReader(file, (256<<10)+1))
	if err != nil {
		return fmt.Errorf("recovery: read transaction: %w", err)
	}
	if len(data) > 256<<10 {
		return errors.New("recovery: transaction exceeds size limit")
	}
	if err := json.Unmarshal(data, value); err != nil {
		return fmt.Errorf("recovery: decode transaction: %w", err)
	}
	return nil
}

func writeTransaction(dir, name string, value any) error {
	if saved, ok := value.(intent); ok {
		return writeIntentTransaction(dir, name, saved)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("recovery: encode transaction: %w", err)
	}
	if len(data) > 256<<10 {
		return errors.New("recovery: transaction exceeds size limit")
	}
	return atomicWrite(dir, name, data)
}
func writeIntentTransaction(dir, name string, saved intent) error {
	files, err := execution.OpenFiles(filepath.Dir(filepath.Dir(dir)))
	if err != nil {
		return recoveryBoundaryError("open recovery transaction root", err)
	}
	relative := filepath.Join(filepath.Base(filepath.Dir(dir)), filepath.Base(dir), name)
	_, err = files.PublishBounded(relative, saved, false, 256<<10)
	return errors.Join(err, files.Close())
}

func recoveryBoundaryError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func matchesReplacement(saved intent, replacement Source) bool {
	return replacement.RecoveredFrom == saved.SourceID && replacement.Reservation != nil && *replacement.Reservation == saved.Launch.Reservation
}
func renewRecoveryIntent(ctx context.Context, cfg Config, dir string, saved intent) (intent, error) {
	ref := saved.Launch.Reservation
	if saved.Phase != phaseDispatched && saved.Phase != phaseReserved || ref.BootID == "" || cfg.BootID == "" || ref.BootID == cfg.BootID {
		return saved, nil
	}
	if ref.Purpose != session.Recovery {
		return saved, ErrUncertain
	}
	ref, err := cfg.Runtime.Renew(ctx, ref)
	if err != nil {
		return saved, recoveryBoundaryError("renew recovery reservation", err)
	}
	if ref.Purpose != session.Recovery || ref.ID != saved.Launch.ID || ref.Instance != saved.Launch.Reservation.Instance || ref.BootID != cfg.BootID {
		return saved, ErrUncertain
	}
	saved.Launch.Reservation = ref
	saved.Phase = phaseReserved
	return saved, writeTransaction(dir, intentName(saved), saved)
}
