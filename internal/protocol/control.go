package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shaul/mesh/internal/agentresume"
	"github.com/shaul/mesh/internal/hostmetrics"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/wake"
)

// Control message type names.
const (
	TypeAppRequest           = "app.request"
	TypeAppResult            = "app.result"
	TypeAppRegistry          = "app.registry"
	TypeAttach               = "session.attach"
	TypeAttachDetached       = "session.attach-detached"
	TypeAttached             = "session.attached"
	TypeDetach               = "session.detach"
	TypeExit                 = "session.exit"
	TypeResize               = "terminal.resize"
	TypeSignal               = "session.signal"
	TypeKill                 = "session.kill"
	TypeCreate               = "session.create"
	TypeCreated              = "session.created"
	TypeList                 = "session.list"
	TypeListed               = "session.listed"
	TypeCatalogContinue      = "catalog.continue"
	TypeInspect              = "session.inspect"
	TypeInspected            = "session.inspected"
	TypeContainment          = "session.containment"
	TypeContained            = "session.contained"
	TypeNest                 = "session.nest"
	TypeNesting              = "session.nesting"
	TypeLogs                 = "session.logs"
	TypeRemove               = "session.remove"
	TypeLogged               = "session.logged"
	TypeHostInfo             = "host.info"
	TypeUpdateCheck          = "update.check"
	TypeUpdateScheduled      = "update.scheduled"
	TypeUpdateEvidence       = "update.evidence"
	TypeUpdateEvidenceResult = "update.evidence.result"
	TypeFleetProfileSync     = "fleet.profile.sync"
	TypeFleetProfilePut      = "fleet.profile.put"
	TypeFleetProfileResult   = "fleet.profile.result"
	TypeHostContext          = "host.context"
	TypeHostContextResult    = "host.context.result"
	TypeHostRename           = "host.rename"
	TypeHostRenamed          = "host.renamed"
	TypeServicePreview       = "service.preview"
	TypeServicePreviewed     = "service.previewed"
	TypeServiceUpsert        = "service.upsert"
	TypeServiceLabel         = "service.label"
	TypeServiceList          = "service.list"
	TypeServiceDelete        = "service.delete"
	TypeServiceStart         = "service.start"
	TypeServiceStop          = "service.stop"
	TypeCertificateInstall   = "certificate.install"
	TypeCopyRequest          = "copy.request"
	TypeCopyResult           = "copy.result"

	TypeHostInfoResult       = "host.info.result"
	TypeServiceUpserted      = "service.upserted"
	TypeServiceLabeled       = "service.labeled"
	TypeServiceListed        = "service.listed"
	TypeServiceDeleted       = "service.deleted"
	TypeCertificateInstalled = "certificate.installed"
	TypeOK                   = "ok"
	TypeError                = "error"
)

// Log request limits keep one JSON control response below MaxPayload after
// base64 encoding.
const (
	DefaultLogTail = 64 << 10
	MaxLogTail     = 1 << 20
)

// Reasons a worker ends an attachment.
const (
	ReasonStolen   = "stolen"   // another client attached
	ReasonAttached = "attached" // detached-only attachment found an existing client
	ReasonClient   = "client"   // client asked to detach
	ReasonExited   = "exited"   // the session's process ended
	ReasonKilled   = "killed"   // the session was ended on request
	// ReasonHibernating refuses an attachment while the worker stops its
	// agent; the session resumes through recovery once the worker is gone.
	ReasonHibernating = "hibernating"
)

// SessionInfo is the transport representation of durable session metadata.
type SessionInfo struct {
	RecoveryPending        bool             `json:"recoveryPending,omitempty"`
	AgentStatus            string           `json:"agentStatus,omitempty"`
	Recovery               *recovery.Record `json:"recovery,omitempty"`
	RecoveryDetailsOmitted bool             `json:"recoveryDetailsOmitted,omitempty"`
	RecoveryError          string           `json:"recoveryError,omitempty"`
	ReplacementID          string           `json:"replacementId,omitempty"`
	RecoveredFrom          string           `json:"recoveredFrom,omitempty"`
	ID                     string           `json:"id"`
	HostID                 string           `json:"hostId"`
	Command                []string         `json:"command"`
	Cwd                    string           `json:"cwd"`
	State                  string           `json:"state"`
	CreatedAt              time.Time        `json:"createdAt"`
	LastAttachedAt         *time.Time       `json:"lastAttachedAt,omitempty"`
	ExitCode               *int             `json:"exitCode,omitempty"`
	LastOutputSequence     uint64           `json:"lastOutputSequence"`
	// DetachedAt is when the last client left a live session. Idle policy
	// measures from here, not from LastAttachedAt, which marks the start of
	// an attachment that may have lasted days.
	DetachedAt *time.Time `json:"detachedAt,omitempty"`
	// Hibernated is set on an exited session whose agent was stopped to free
	// memory and resumes on the next attach. Its State stays exited so older
	// clients, which reject unknown states, still list the host.
	Hibernated *recovery.Hibernation `json:"hibernated,omitempty"`
	// MemoryBytes is the proportional memory of the session's process tree,
	// zero when the host cannot measure it.
	MemoryBytes uint64 `json:"memoryBytes,omitempty"`
	// Label says what the daemon started the session for, such as "serve
	// /dev"; empty for a session someone asked for.
	Label string `json:"label,omitempty"`
}

// LastActiveAt includes durable output and checkpoint changes as well as use.
func (s SessionInfo) LastActiveAt() time.Time {
	latest := s.CreatedAt
	if s.LastAttachedAt != nil && s.LastAttachedAt.After(latest) {
		latest = *s.LastAttachedAt
	}
	if s.Recovery == nil {
		return latest
	}
	for _, updated := range []time.Time{s.Recovery.CheckpointAt, s.Recovery.LastOutputAt} {
		if updated.After(latest) {
			latest = updated
		}
	}
	return latest
}

// HostRename uses an exact destination and the caller's last observed revision.
type HostRename struct {
	TargetID         string `json:"targetId"`
	MachineName      string `json:"machineName"`
	ExpectedRevision uint64 `json:"expectedRevision"`
}

type HostUpdateSummary struct {
	Mode           string             `json:"mode"`
	Phase          string             `json:"phase"`
	Revision       uint64             `json:"revision"`
	Installation   string             `json:"installation"`
	Target         *HostUpdateRelease `json:"target"`
	Next           *HostUpdateRelease `json:"next"`
	Head           *HostUpdateRelease `json:"head"`
	Latest         *HostUpdateRelease `json:"latest"`
	LatestEpoch    uint32             `json:"latestEpoch"`
	SourceVerified bool               `json:"sourceVerified"`
	Lag            *uint64            `json:"lag"`
	Pending        string             `json:"pending"`
	WaitingState   string             `json:"waitingState"`
	WaitingPeer    string             `json:"waitingPeer,omitempty"`
	PendingSince   *time.Time         `json:"pendingSince"`
	Soak           time.Duration      `json:"soak"`
	ObservedAt     *time.Time         `json:"observedAt"`
	Last           *HostUpdateCommit  `json:"last"`
	Problem        string             `json:"problem,omitempty"`
}

type HostUpdateRelease struct {
	Version     string     `json:"version"`
	Metadata    string     `json:"metadata"`
	PublishedAt *time.Time `json:"publishedAt"`
}

type HostUpdateCommit struct {
	Version  string    `json:"version"`
	Metadata string    `json:"metadata"`
	Binary   string    `json:"binary"`
	At       time.Time `json:"at"`
}

// HostInfo is the transport representation of one daemon's identity.
type HostInfo struct {
	MachineName               string             `json:"machineName,omitempty"`
	NameRevision              uint64             `json:"nameRevision,omitempty"`
	Build                     *release.Build     `json:"build,omitempty"`
	UpdateEvidenceSupported   bool               `json:"updateEvidenceSupported,omitempty"`
	HostUpdate                *HostUpdateSummary `json:"hostUpdate,omitempty"`
	UpdateSupported           bool               `json:"updateSupported,omitempty"`
	RecoverySupported         bool               `json:"recoverySupported,omitempty"`
	ServiceHealthSupported    bool               `json:"serviceHealthSupported,omitempty"`
	FilesSupported            bool               `json:"filesSupported,omitempty"`
	ExecutionPipeSupported    bool               `json:"executionPipeSupported,omitempty"`
	ExecutionContextSupported bool               `json:"executionContextSupported,omitempty"`
	MCPHostingSupported       bool               `json:"mcpHostingSupported,omitempty"`
	ID                        string             `json:"id"`
	MeshIdentity              string             `json:"meshIdentity"`
	Account                   string             `json:"account,omitempty"`
	TailscaleName             string             `json:"tailscaleName,omitempty"`
	PrivateName               string             `json:"privateName,omitempty"`
	Wake                      *wake.Grant        `json:"wake,omitempty"`
}

// ServiceInfo is the transport representation of one origin service and its
// current health. The daemon ignores Healthy and Problem in client definitions.
type ServiceInfo struct {
	DisplayName string `json:"displayName,omitempty"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Target      string `json:"target"`

	PrivateHost string `json:"privateHost,omitempty"`

	Isolate       bool   `json:"isolate,omitempty"`
	Healthy       bool   `json:"healthy"`
	HealthUnknown bool   `json:"healthUnknown,omitempty"`
	Problem       string `json:"problem,omitempty"`

	Listens   []ServiceListen `json:"listens,omitempty"`
	Run       *ServiceRun     `json:"run,omitempty"`
	LocalOnly bool            `json:"localOnly,omitempty"`
	// Demand is the live state of an on-demand route. Like Healthy, the
	// daemon ignores it in client definitions.
	Demand *ServiceDemand `json:"demand,omitempty"`
}

// ServiceListen binds 127.0.0.1:Public on the origin and proxies it to
// 127.0.0.1:Upstream.
type ServiceListen struct {
	Public   int `json:"public"`
	Upstream int `json:"upstream"`
}

// ServiceRun is the launch recipe that makes a proxy route on-demand.
type ServiceRun struct {
	Command            string   `json:"command"`
	Cwd                string   `json:"cwd"`
	Env                []string `json:"env,omitempty"`
	IdleMillis         int64    `json:"idleMs,omitempty"`
	ReadyTimeoutMillis int64    `json:"readyTimeoutMs,omitempty"`
	// KeepRunning starts the command at once, never stops it for idleness and
	// starts it again after it exits. IdleMillis is then zero.
	KeepRunning bool `json:"keepRunning,omitempty"`
}

// On-demand route states.
const (
	DemandStopped  = "stopped"
	DemandStarting = "starting"
	DemandRunning  = "running"
	DemandStopping = "stopping"
	DemandFailed   = "failed"
)

// ServiceDemand is what an on-demand route is doing now.
type ServiceDemand struct {
	State       string `json:"state"`
	Connections int    `json:"connections,omitempty"`
	SessionID   string `json:"sessionId,omitempty"`
	// Held is a kept route that `mesh serve stop` stopped. It stays stopped
	// until `mesh serve start`, a change of its definition, or a daemon
	// restart. State still says whether that stop has finished.
	Held bool `json:"held,omitempty"`
	// Failure says why the last start failed, or why the session ended.
	Failure string `json:"failure,omitempty"`
	// Unbound lists listener ports the daemon could not bind, with why.
	Unbound []string `json:"unbound,omitempty"`
}

// ServicePreview is the origin-authoritative interpretation of a requested
// private service before mutation.
type ServicePreview struct {
	Service ServiceInfo `json:"service"`
}

// CertificateInstall is a certificate bundle signed by the configured
// renewer for one exact origin identity.
type CertificateInstall struct {
	Profile        string `json:"profile"`
	Environment    string `json:"environment"`
	TargetID       string `json:"targetId"`
	SignerID       string `json:"signerId"`
	PrivateName    string `json:"privateName,omitempty"`
	CertificatePEM []byte `json:"certificatePem"`
	PrivateKeyPEM  []byte `json:"privateKeyPem"`
	Signature      []byte `json:"signature"`
}

// Control is the envelope for every JSON control message. Unused fields are
// omitted so messages stay readable on the wire during debugging.
type Control struct {
	Context              json.RawMessage       `json:"context,omitempty"`
	App                  json.RawMessage       `json:"app,omitempty"`
	Copy                 json.RawMessage       `json:"copy,omitempty"`
	Files                json.RawMessage       `json:"files,omitempty"`
	Update               json.RawMessage       `json:"update,omitempty"`
	AgentLaunch          *agentresume.Launch   `json:"agentLaunch,omitempty"`
	AgentEvent           *agentresume.Event    `json:"agentEvent,omitempty"`
	AgentPID             int                   `json:"agentPid,omitempty"`
	AgentToken           string                `json:"agentToken,omitempty"`
	AgentHostID          string                `json:"agentHostId,omitempty"`
	AgentExpectedID      string                `json:"agentExpectedId,omitempty"`
	AgentExplicit        bool                  `json:"agentExplicit,omitempty"`
	AgentLookupOnly      bool                  `json:"agentLookupOnly,omitempty"`
	AgentVerified        bool                  `json:"agentVerified,omitempty"`
	AgentProvider        agentresume.Provider  `json:"agentProvider,omitempty"`
	RecoveryAction       string                `json:"recoveryAction,omitempty"`
	Recovery             *recovery.Record      `json:"recovery,omitempty"`
	RecoveryResult       *recovery.Result      `json:"recoveryResult,omitempty"`
	RecoverySupported    bool                  `json:"recoverySupported,omitempty"`
	RecoveryCommand      *recovery.Command     `json:"recoveryCommand,omitempty"`
	ClearRecoveryCommand bool                  `json:"clearRecoveryCommand,omitempty"`
	HibernateIdleMillis  int64                 `json:"hibernateIdleMs,omitempty"`
	ShellPID             int                   `json:"shellPid,omitempty"`
	ShellDirectory       string                `json:"shellDirectory,omitempty"`
	ShellExecutable      string                `json:"shellExecutable,omitempty"`
	Rename               *HostRename           `json:"rename,omitempty"`
	Type                 string                `json:"type"`
	RequestID            string                `json:"requestId,omitempty"`
	SessionID            string                `json:"sessionId,omitempty"`
	Watch                *StateWatch           `json:"watch,omitempty"`
	StateSnapshot        *StateSnapshot        `json:"stateSnapshot,omitempty"`
	StateEvent           *StateEvent           `json:"stateEvent,omitempty"`
	StateCurrent         *StateCurrent         `json:"stateCurrent,omitempty"`
	Metrics              *hostmetrics.Snapshot `json:"metrics,omitempty"`

	WakeGrant   *wake.Grant `json:"wakeGrant,omitempty"`
	WakeAllowed *bool       `json:"wakeAllowed,omitempty"`
	WakeCanSend bool        `json:"wakeCanSend,omitempty"`
	WakeState   wake.State  `json:"wakeState,omitempty"`
	WakeSender  string      `json:"wakeSender,omitempty"`

	// Attach / create / inspect / containment
	LastSeq     *uint64  `json:"lastSeq,omitempty"` // exact resume point; nil requests a screen snapshot
	Tail        int      `json:"tail,omitempty"`    // trailing bytes wanted by non-attach consumers
	Cols        int      `json:"cols,omitempty"`
	Rows        int      `json:"rows,omitempty"`
	PreviewCols int      `json:"previewCols,omitempty"`
	PreviewRows int      `json:"previewRows,omitempty"`
	Command     []string `json:"command,omitempty"`
	Cwd         string   `json:"cwd,omitempty"`
	Terminfo    []byte   `json:"terminfo,omitempty"` // resolved ncurses source for Term
	Term        string   `json:"term,omitempty"`     // client's TERM; a session without one is not a terminal
	Depth       int      `json:"depth,omitempty"`    // nesting level of the session being created
	// ContainingSessions is ordered from the client process's immediate Mesh
	// session outward. Attach carries the upstream path; a containment response
	// prepends the worker that answered it.
	ContainingSessions []SessionIdentity `json:"containingSessions,omitempty"`
	NestedSession      *SessionIdentity  `json:"nestedSession,omitempty"`
	Nested             []SessionIdentity `json:"nested,omitempty"`
	// Attach requests promise dynamic detach keys across the full upstream path.
	// Responses distinguish supported nesting from a legacy worker or attacher.
	NestingSupported bool `json:"nestingSupported,omitempty"`

	// Attached
	Seq      uint64 `json:"seq,omitempty"`      // next byte offset the client will receive
	Snapshot bool   `json:"snapshot,omitempty"` // one rendered screen frame follows before live data

	// Exit / detach
	ExitCode *int   `json:"exitCode,omitempty"`
	Reason   string `json:"reason,omitempty"`

	// Signal
	Signal string `json:"signal,omitempty"`

	// List / host info
	// Lean omits display-independent recovery details. Absent keeps the full
	// catalog for older clients; older daemons ignore this additive option.
	Lean       bool          `json:"lean,omitempty"`
	Sessions   []SessionInfo `json:"sessions,omitempty"`
	More       bool          `json:"more,omitempty"`
	Page       int           `json:"page,omitempty"`
	Host       *HostInfo     `json:"host,omitempty"`
	FleetHosts []FleetHost   `json:"fleetHosts,omitempty"`

	// Inspect
	Inspection *SessionInspection `json:"inspection,omitempty"`
	// HumanSessionOnly limits session list, inspect and hibernate to
	// sessions a person started. mesh mcp sets it, so an agent's
	// human-session tools never reach keyed jobs, service workers or apps.
	HumanSessionOnly bool `json:"humanSessionOnly,omitempty"`
	// ScreenSource says where a terminal job's screen came from: "live"
	// from its worker, or "saved" from its last checkpoint.
	ScreenSource string `json:"screenSource,omitempty"`
	// RecoveryRequireInterrupted refuses recovery of a live source under
	// the host's recovery lock.
	RecoveryRequireInterrupted bool `json:"recoveryRequireInterrupted,omitempty"`

	// Logs
	Output []byte `json:"output,omitempty"`

	// Services
	ServiceName        string          `json:"serviceName,omitempty"`
	ServiceDisplayName string          `json:"serviceDisplayName,omitempty"`
	Service            *ServiceInfo    `json:"service,omitempty"`
	Services           []ServiceInfo   `json:"services,omitempty"`
	ServicePreview     *ServicePreview `json:"servicePreview,omitempty"`

	// Certificate distribution
	Certificate            *CertificateInstall `json:"certificate,omitempty"`
	CertificateFingerprint string              `json:"certificateFingerprint,omitempty"`
	CertificateEnvironment string              `json:"certificateEnvironment,omitempty"`
	CertificateProfile     string              `json:"certificateProfile,omitempty"`
	CertificatePrivateName string              `json:"certificatePrivateName,omitempty"`

	// Keyed detached admission is distinct from legacy correlation IDs.
	ExecutionKind      string                `json:"kind,omitempty"`
	RequestKey         string                `json:"requestKey,omitempty"`
	ExecutionReceipt   *ExecutionReceipt     `json:"executionReceipt,omitempty"`
	ExecutionReceipts  []ExecutionReceipt    `json:"executionReceipts,omitempty"`
	ExecutionListAll   bool                  `json:"listAll,omitempty"`
	ExecutionListLimit int                   `json:"listLimit,omitempty"`
	ExecutionNextPage  *string               `json:"executionNextPage,omitempty"`
	Instance           string                `json:"instance,omitempty"`
	Stream             string                `json:"stream,omitempty"`
	Cursor             string                `json:"cursor,omitempty"`
	MaxBytes           int                   `json:"maxBytes,omitempty"`
	TimeoutMillis      int                   `json:"timeoutMillis,omitempty"`
	ExecutionPage      *ExecutionPage        `json:"executionPage,omitempty"`
	ExecutionWait      string                `json:"executionWait,omitempty"`
	ExecutionDelivery  string                `json:"executionDelivery,omitempty"`
	Stdin              string                `json:"stdin,omitempty"`
	WriteKey           string                `json:"writeKey,omitempty"`
	InputOffset        *uint64               `json:"inputOffset,string,omitempty"`
	InputBytes         []byte                `json:"inputBytes,omitempty"`
	InputEOF           bool                  `json:"inputEOF,omitempty"`
	InputReceipt       *session.InputReceipt `json:"inputReceipt,omitempty"`
	LaunchDigest       string                `json:"launchDigest,omitempty"`

	// WaitMillis and OutputBytes let execution.create also wait for the job
	// and return its first output pages, so a short command costs one round
	// trip. The pages come back in ExecutionOutput, one per stream.
	WaitMillis      int             `json:"waitMillis,omitempty"`
	OutputBytes     int             `json:"outputBytes,omitempty"`
	ExecutionOutput []ExecutionPage `json:"executionOutput,omitempty"`
	// ExecutionRun is the one reply to an execution.run.
	ExecutionRun *ExecutionRunResult `json:"executionRun,omitempty"`

	// Application callers (see internal/appcaller) and execution contexts.
	// Caller is the encoded credential; it travels only inside this
	// authenticated control and is never echoed. Administration marks an
	// explicit whole-account CLI operation on application-owned work.
	Caller           CallerCredential         `json:"caller,omitempty"`
	Administration   bool                     `json:"administration,omitempty"`
	ExecutionContext *ExecutionContextRequest `json:"executionContext,omitempty"`
	ContextInfo      *ExecutionContextInfo    `json:"contextInfo,omitempty"`
	ContextInfos     []ExecutionContextInfo   `json:"contextInfos,omitempty"`
	// ContextNextCursor continues a context.list reply that did not fit.
	ContextNextCursor string `json:"contextNextCursor,omitempty"`

	// Error
	ErrorCode string `json:"errorCode,omitempty"`
	Message   string `json:"message,omitempty"`
}

// Encode marshals c for a control frame.
func (c Control) Encode() ([]byte, error) { return json.Marshal(c) }

// DecodeControl parses a control frame payload.
func DecodeControl(payload []byte) (Control, error) {
	var c Control
	if err := validateExecutionRaw(payload); err != nil {
		return c, &ExecutionValidationError{Err: err}
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return c, fmt.Errorf("protocol: decode control: %w", err)
	}
	if c.Type == TypeFleetProfileSync || c.Type == TypeUpdateCheck {
		if err := validateSignalPayload(c.Type, payload); err != nil {
			return c, err
		}
	}
	if c.Type == "" {
		return c, fmt.Errorf("protocol: control message without type")
	}
	return c, nil
}

// WriteControlMsg encodes and sends c.
func (fw *Writer) WriteControlMsg(c Control) error {
	b, err := c.Encode()
	if err != nil {
		return err
	}
	return fw.WriteControl(b)
}

func validateSignalPayload(kind string, payload []byte) error {
	var signal struct {
		Type      string `json:"type"`
		RequestID string `json:"requestId,omitempty"`
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&signal); err != nil {
		return fmt.Errorf("protocol: %s accepts no payload: %w", kind, err)
	}
	return nil
}
