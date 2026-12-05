package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/access"
	"github.com/shaul/mesh/internal/hostmetrics"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/transfer"
	"github.com/shaul/mesh/internal/wake"
)

func TestControlDispatcherRejectsDuplicateAndInvalidRegistrations(t *testing.T) {
	d := newControlDispatcher()
	noopUnary := func(context.Context, *clientSession, protocol.Control) (protocol.Control, bool, error) {
		return protocol.Control{}, true, nil
	}
	noopStream := func(context.Context, *clientSession, protocol.Control) (bool, bool, error) {
		return true, false, nil
	}

	if err := d.registerUnary("", noopUnary); !errors.Is(err, errInvalidControlRegistration) {
		t.Fatalf("empty unary registration = %v, want invalid registration", err)
	}
	if err := d.registerUnary(protocol.TypeHostInfo, nil); !errors.Is(err, errInvalidControlRegistration) {
		t.Fatalf("nil unary handler = %v, want invalid registration", err)
	}
	if err := d.registerStream("", noopStream); !errors.Is(err, errInvalidControlRegistration) {
		t.Fatalf("empty stream registration = %v, want invalid registration", err)
	}
	if err := d.registerStream(protocol.TypeStateWatch, nil); !errors.Is(err, errInvalidControlRegistration) {
		t.Fatalf("nil stream handler = %v, want invalid registration", err)
	}

	if err := d.registerUnary(protocol.TypeHostInfo, noopUnary); err != nil {
		t.Fatalf("first unary registration failed: %v", err)
	}
	if err := d.registerUnary(protocol.TypeHostInfo, noopUnary); !errors.Is(err, errDuplicateControl) {
		t.Fatalf("duplicate unary registration = %v, want duplicate error", err)
	}
	if err := d.registerStream(protocol.TypeHostInfo, noopStream); !errors.Is(err, errDuplicateControl) {
		t.Fatalf("cross-kind stream registration = %v, want duplicate error", err)
	}

	if err := d.registerStream(protocol.TypeStateWatch, noopStream); err != nil {
		t.Fatalf("first stream registration failed: %v", err)
	}
	if err := d.registerStream(protocol.TypeStateWatch, noopStream); !errors.Is(err, errDuplicateControl) {
		t.Fatalf("duplicate stream registration = %v, want duplicate error", err)
	}
	if err := d.registerUnary(protocol.TypeStateWatch, noopUnary); !errors.Is(err, errDuplicateControl) {
		t.Fatalf("cross-kind unary registration = %v, want duplicate error", err)
	}
}

func TestControlDispatcherSeparatesUnaryAndStreamRoutesWithoutOverlap(t *testing.T) {
	lc := mustServerTestLifecycle(t, &serverTestCatalog{}, failingServerTestConnector())
	server, err := newClientServer(lc, failingServerTestConnector(), noServiceControl{})
	if err != nil {
		t.Fatal(err)
	}

	for kind := range server.dispatcher.unary {
		if _, overlap := server.dispatcher.stream[kind]; overlap {
			t.Fatalf("control type %q registered in both unary and stream tables", kind)
		}
	}

	wantStream := []string{
		protocol.TypeUpdateCheck,
		protocol.TypeStateWatch,
		protocol.TypeExecutionCreate, protocol.TypeExecutionRequest, protocol.TypeExecutionWait,
		protocol.TypeExecutionLogs, protocol.TypeExecutionSignal, protocol.TypeExecutionKill,
		protocol.TypeExecutionRemove, protocol.TypeExecutionInput, protocol.TypeExecutionInspect,
		protocol.TypeExecutionResize, protocol.TypeExecutionScreen, protocol.TypeExecutionList,
		protocol.TypeExecutionRun,
		protocol.TypeContextOpen, protocol.TypeContextGet, protocol.TypeContextUpdate,
		protocol.TypeContextList, protocol.TypeContextClose, protocol.TypeContextReceipt,
		protocol.TypeFileRead, protocol.TypeFileList, protocol.TypeFileSearch,
		protocol.TypeFileWrite, protocol.TypeFilePatch,
	}
	for _, kind := range wantStream {
		if _, ok := server.dispatcher.lookupStream(kind); !ok {
			t.Errorf("stream route missing %q", kind)
		}
	}

	wantUnary := []string{
		protocol.TypeCopyRequest,
		protocol.TypeHostMetrics,
		protocol.TypeUsageRead,
		protocol.TypeUsageRearm,
		protocol.TypeCreate, protocol.TypeList, protocol.TypeHostRename, protocol.TypeHostInfo,
		protocol.TypeLogs, protocol.TypeRemove, protocol.TypeInspect, protocol.TypeSignal,
		protocol.TypeKill, protocol.TypeHibernate, protocol.TypeRecover, protocol.TypeRecoveryRead,
		protocol.TypeRecoveryCommand,
		protocol.TypeAppRequest,
		protocol.TypeFleetHosts,
		protocol.TypeFleetProfilePut, protocol.TypeFleetProfileSync,
		protocol.TypeHostContext,
		protocol.TypeServicePreview, protocol.TypeServiceUpsert, protocol.TypeServiceLabel,
		protocol.TypeServiceList, protocol.TypeServiceDelete, protocol.TypeServiceStart,
		protocol.TypeServiceStop,
		protocol.TypeWakeConfigure, protocol.TypeWakeProbe, protocol.TypeWakeSend,
		protocol.TypeWakeRemember,
	}
	for _, kind := range wantUnary {
		if _, ok := server.dispatcher.lookupUnary(kind); !ok {
			t.Errorf("unary route missing %q", kind)
		}
	}

	if got, want := len(server.dispatcher.stream), len(wantStream); got != want {
		t.Fatalf("stream route count = %d, want %d", got, want)
	}
	if got, want := len(server.dispatcher.unary), len(wantUnary); got != want {
		t.Fatalf("unary route count = %d, want %d", got, want)
	}
}

func TestControlDispatchUnknownDisabledAndMalformedFrames(t *testing.T) {
	client := newServerTestConn()
	lc := mustServerTestLifecycle(t, &serverTestCatalog{}, failingServerTestConnector())
	server, err := newClientServer(lc, failingServerTestConnector(), noServiceControl{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Handle(localServerContext(context.Background()), client) }()

	// Unknown control type returns ErrorCodeUnknownControl.
	client.pushRead(serverControlFrame(t, protocol.Control{Type: "future.control", RequestID: "unk-1"}))
	resp := decodeServerControl(t, client.nextWrite(t))
	if resp.Type != protocol.TypeError || resp.RequestID != "unk-1" || resp.ErrorCode != protocol.ErrorCodeUnknownControl {
		t.Fatalf("unknown control reply = %+v", resp)
	}

	// Disabled optional subsystems (apps, fleet, fleetProfile, context, files, state, metrics, wake)
	// fall through to ErrorCodeUnknownControl.
	disabledTypes := []string{
		protocol.TypeAppRequest,
		protocol.TypeFleetHosts,
		protocol.TypeFleetProfilePut,
		protocol.TypeFleetProfileSync,
		protocol.TypeHostContext,
		protocol.TypeFileRead,
		protocol.TypeStateWatch,
		protocol.TypeHostMetrics,
		protocol.TypeWakeProbe,
	}
	for _, kind := range disabledTypes {
		reqID := "disabled-" + kind
		client.pushRead(serverControlFrame(t, protocol.Control{Type: kind, RequestID: reqID}))
		got := decodeServerControl(t, client.nextWrite(t))
		if got.Type != protocol.TypeError || got.RequestID != reqID || got.ErrorCode != protocol.ErrorCodeUnknownControl {
			t.Fatalf("disabled %s reply = %+v, want %s", kind, got, protocol.ErrorCodeUnknownControl)
		}
	}

	// Malformed JSON payload returns a decode error and keeps connection alive.
	client.pushRead(protocol.Frame{Kind: protocol.KindControl, Payload: []byte(`{"type":`)})
	malformed := decodeServerControl(t, client.nextWrite(t))
	if malformed.Type != protocol.TypeError || !strings.Contains(malformed.Message, "decode client control") {
		t.Fatalf("malformed control reply = %+v", malformed)
	}

	// Stray caller on a non-caller control is rejected before dispatch.
	client.pushRead(serverControlFrame(t, protocol.Control{Type: protocol.TypeHostInfo, RequestID: "stray-1", Caller: "token"}))
	stray := decodeServerControl(t, client.nextWrite(t))
	if stray.Type != protocol.TypeError || stray.RequestID != "stray-1" || !strings.Contains(stray.Message, "application caller") {
		t.Fatalf("stray caller reply = %+v", stray)
	}

	// Stray humanSessionOnly on a lifecycle control is rejected by lifecycle.
	client.pushRead(serverControlFrame(t, protocol.Control{Type: protocol.TypeHostInfo, RequestID: "human-1", HumanSessionOnly: true}))
	human := decodeServerControl(t, client.nextWrite(t))
	if human.Type != protocol.TypeError || human.RequestID != "human-1" || !strings.Contains(human.Message, "humanSessionOnly") {
		t.Fatalf("stray humanSessionOnly reply = %+v", human)
	}

	// Copy control with humanSessionOnly keeps pre-lifecycle handler parity.
	copyClosePayload, err := json.Marshal(transfer.Request{Action: "close"})
	if err != nil {
		t.Fatal(err)
	}
	client.pushRead(serverControlFrame(t, protocol.Control{
		Type:             protocol.TypeCopyRequest,
		RequestID:        "human-copy-1",
		HumanSessionOnly: true,
		Copy:             copyClosePayload,
	}))
	humanCopy := decodeServerControl(t, client.nextWrite(t))
	if humanCopy.Type != protocol.TypeCopyResult || humanCopy.RequestID != "human-copy-1" {
		t.Fatalf("copy.request with humanSessionOnly = %+v, want %s", humanCopy, protocol.TypeCopyResult)
	}

	// Connection remains healthy and serves a subsequent valid request.
	client.pushRead(serverControlFrame(t, protocol.Control{Type: protocol.TypeHostInfo, RequestID: "ok-after-errors"}))
	okResp := decodeServerControl(t, client.nextWrite(t))
	if okResp.Type != protocol.TypeHostInfoResult || okResp.RequestID != "ok-after-errors" || okResp.Host == nil {
		t.Fatalf("post-error host.info = %+v", okResp)
	}

	client.pushReadError(io.EOF)
	if err := waitServerResult(t, done, "dispatch error handling"); err != nil {
		t.Fatal(err)
	}
}

func TestControlDispatchDeniesUnauthenticatedClient(t *testing.T) {
	lc := mustServerTestLifecycle(t, &serverTestCatalog{}, failingServerTestConnector())
	server, err := newClientServer(lc, failingServerTestConnector(), noServiceControl{})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Handle(context.Background(), newServerTestConn()); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("unauthenticated Handle = %v, want %v", err, access.ErrDenied)
	}
}

func TestHostInfoWakeOwnedByLifecycleNotDispatcher(t *testing.T) {
	wantGrant := wake.Grant{
		TargetID:  "host-a",
		Enabled:   true,
		IssuedAt:  time.Now().UTC().Add(-time.Minute),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	lc := mustLifecycle(t, lifecycleConfig{
		Catalog:     &serverTestCatalog{},
		Connector:   failingServerTestConnector(),
		Host:        storage.Host{ID: "host-a", MeshIdentity: "mesh-key"},
		SessionsDir: compactSocketTempDir(t),
		WakeInfo: func() *wake.Grant {
			copyGrant := wantGrant
			return &copyGrant
		},
	})

	// Directly calling lifecycle.HandleControl populates Host.Wake without clientServer involvement.
	direct, handled, err := lc.HandleControl(context.Background(), protocol.Control{Type: protocol.TypeHostInfo, RequestID: "direct-1"})
	if err != nil || !handled {
		t.Fatalf("direct host.info = %+v, handled=%v, err=%v", direct, handled, err)
	}
	if direct.Host == nil || direct.Host.Wake == nil || direct.Host.Wake.TargetID != wantGrant.TargetID || !direct.Host.Wake.Enabled {
		t.Fatalf("direct Host.Wake = %+v, want %+v", direct.Host, wantGrant)
	}

	// Wire dispatch through clientServer (with server.wake == nil) preserves Host.Wake from lifecycle.
	server, err := newClientServer(lc, failingServerTestConnector(), noServiceControl{})
	if err != nil {
		t.Fatal(err)
	}
	client := newServerTestConn()
	done := make(chan error, 1)
	go func() { done <- server.Handle(localServerContext(context.Background()), client) }()

	client.pushRead(serverControlFrame(t, protocol.Control{Type: protocol.TypeHostInfo, RequestID: "wire-1"}))
	wire := decodeServerControl(t, client.nextWrite(t))
	if wire.Type != protocol.TypeHostInfoResult || wire.Host == nil || wire.Host.Wake == nil || wire.Host.Wake.TargetID != wantGrant.TargetID {
		t.Fatalf("wire Host.Wake = %+v, want %+v", wire.Host, wantGrant)
	}

	// state.watch read also gets Host.Wake directly from lifecycle.
	server.state = newStateBroker(1, time.Now)
	watchResp := server.stateRequest(localServerContext(context.Background()), serverControlFrame(t, protocol.Control{Type: protocol.TypeHostInfo, RequestID: "watch-1"}))
	if watchResp.Type != protocol.TypeHostInfoResult || watchResp.Host == nil || watchResp.Host.Wake == nil || watchResp.Host.Wake.TargetID != wantGrant.TargetID {
		t.Fatalf("watch Host.Wake = %+v, want %+v", watchResp.Host, wantGrant)
	}

	client.pushReadError(io.EOF)
	if err := waitServerResult(t, done, "host.info wake ownership"); err != nil {
		t.Fatal(err)
	}
}

func TestWatchSnapshotDoesNotCacheStaleWakeGrant(t *testing.T) {
	current := wake.Grant{
		TargetID:  "host-a",
		Enabled:   true,
		Revision:  1,
		IssuedAt:  time.Now().UTC().Add(-time.Minute),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	lc := mustLifecycle(t, lifecycleConfig{
		Catalog:     &serverTestCatalog{},
		Connector:   failingServerTestConnector(),
		Host:        storage.Host{ID: "host-a", MeshIdentity: "mesh-key"},
		SessionsDir: compactSocketTempDir(t),
		WakeInfo: func() *wake.Grant {
			copyGrant := current
			return &copyGrant
		},
	})
	broker := newStateBroker(1, time.Now)
	broker.hostChanged(lc.declaredHostInfo())

	// Revoke wake without changing host name revision, then reconcile broker.
	current.Enabled = false
	current.Revision = 2
	broker.hostChanged(lc.declaredHostInfo())

	sub, snapshot, err := broker.subscribe(protocol.StateWatch{Topics: []string{protocol.TopicHost}})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.unsubscribe(sub)
	if snapshot.Host == nil {
		t.Fatal("watch snapshot missing host")
	}
	if snapshot.Host.Wake != nil {
		t.Fatalf("state.watch snapshot cached wake grant %+v, want nil", snapshot.Host.Wake)
	}

	info, handled, err := lc.HandleControl(context.Background(), protocol.Control{Type: protocol.TypeHostInfo, RequestID: "info-revoked"})
	if err != nil || !handled || info.Host == nil || info.Host.Wake == nil {
		t.Fatalf("host.info after revocation = %+v, handled=%v, err=%v", info, handled, err)
	}
	if info.Host.Wake.Enabled || info.Host.Wake.Revision != 2 {
		t.Fatalf("host.info wake = %+v, want disabled revision 2", info.Host.Wake)
	}
}

type stubControlHandler struct {
	replyType string
	seen      []string
}

func (h *stubControlHandler) HandleControl(_ context.Context, req protocol.Control) (protocol.Control, bool, error) {
	h.seen = append(h.seen, req.Type)
	return protocol.Control{Type: h.replyType, RequestID: req.RequestID}, true, nil
}

func TestControlDispatchWireOutcomeParityAllSubsystems(t *testing.T) {
	sessionsDir := filepath.Join(t.TempDir(), "s")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lc := mustLifecycle(t, lifecycleConfig{
		Catalog:     &serverTestCatalog{},
		Connector:   failingServerTestConnector(),
		Host:        storage.Host{ID: "host-a", MeshIdentity: "mesh-key"},
		SessionsDir: sessionsDir,
	})
	services := &stubControlHandler{replyType: protocol.TypeServiceListed}
	appsStub := &stubControlHandler{replyType: protocol.TypeAppResult}
	fleetStub := &stubControlHandler{replyType: protocol.TypeFleetHostsResult}
	profileStub := &stubControlHandler{replyType: protocol.TypeOK}
	contextStub := &stubControlHandler{replyType: protocol.TypeHostContextResult}
	filesStub := &stubControlHandler{replyType: protocol.TypeFileReadResult}
	power, _, _ := testWakeController(t)

	server, err := newClientServer(lc, failingServerTestConnector(), services)
	if err != nil {
		t.Fatal(err)
	}
	server.apps = appsStub
	server.fleet = fleetStub
	server.fleetProfile = profileStub
	server.context = contextStub
	server.files = filesStub
	server.wake = power
	server.metrics = hostmetrics.New()
	server.state = newStateBroker(1, time.Now)

	client := newServerTestConn()
	done := make(chan error, 1)
	go func() { done <- server.Handle(localServerContext(context.Background()), client) }()

	copyClosePayload, err := json.Marshal(transfer.Request{Action: "close"})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		req      protocol.Control
		wantType string
	}{
		{"lifecycle.host_info", protocol.Control{Type: protocol.TypeHostInfo, RequestID: "r-host"}, protocol.TypeHostInfoResult},
		{"lifecycle.list", protocol.Control{Type: protocol.TypeList, RequestID: "r-list"}, protocol.TypeListed},
		{"copy.close", protocol.Control{Type: protocol.TypeCopyRequest, RequestID: "r-copy", Copy: copyClosePayload}, protocol.TypeCopyResult},
		{"copy.close.human_flag", protocol.Control{Type: protocol.TypeCopyRequest, RequestID: "r-copy-h", Copy: copyClosePayload, HumanSessionOnly: true}, protocol.TypeCopyResult},
		{"host.metrics", protocol.Control{Type: protocol.TypeHostMetrics, RequestID: "r-metrics"}, protocol.TypeHostMetricsResult},
		{"host.metrics.human_flag", protocol.Control{Type: protocol.TypeHostMetrics, RequestID: "r-metrics-h", HumanSessionOnly: true}, protocol.TypeHostMetricsResult},
		{"app.request", protocol.Control{Type: protocol.TypeAppRequest, RequestID: "r-app"}, protocol.TypeAppResult},
		{"app.request.human_flag", protocol.Control{Type: protocol.TypeAppRequest, RequestID: "r-app-h", HumanSessionOnly: true}, protocol.TypeError},
		{"fleet.hosts", protocol.Control{Type: protocol.TypeFleetHosts, RequestID: "r-fleet"}, protocol.TypeFleetHostsResult},
		{"fleet.profile.sync", protocol.Control{Type: protocol.TypeFleetProfileSync, RequestID: "r-profile"}, protocol.TypeOK},
		{"host.context", protocol.Control{Type: protocol.TypeHostContext, RequestID: "r-ctx"}, protocol.TypeHostContextResult},
		{"service.list", protocol.Control{Type: protocol.TypeServiceList, RequestID: "r-svc"}, protocol.TypeServiceListed},
		{"wake.probe.missing_grant", protocol.Control{Type: protocol.TypeWakeProbe, RequestID: "r-wake"}, protocol.TypeError},
		{"update.check.unmanaged", protocol.Control{Type: protocol.TypeUpdateCheck, RequestID: "r-upd"}, protocol.TypeError},
		{"execution.list", protocol.Control{Type: protocol.TypeExecutionList, RequestID: "r-exec"}, protocol.TypeExecutionListed},
		{"context.list.no_caller", protocol.Control{Type: protocol.TypeContextList, RequestID: "r-ctx-list"}, protocol.TypeError},
		{"fs.read", protocol.Control{Type: protocol.TypeFileRead, RequestID: "r-fs"}, protocol.TypeFileReadResult},
		{"fs.read.human_flag", protocol.Control{Type: protocol.TypeFileRead, RequestID: "r-fs-h", HumanSessionOnly: true}, protocol.TypeFileReadResult},
	}

	for _, tc := range cases {
		client.pushRead(serverControlFrame(t, tc.req))
		got := decodeServerControl(t, client.nextWrite(t))
		if got.Type != tc.wantType || got.RequestID != tc.req.RequestID {
			t.Fatalf("%s: reply = %+v, want type=%q requestId=%q", tc.name, got, tc.wantType, tc.req.RequestID)
		}
	}

	// Verify state.watch transitions the stream cleanly and sends the initial snapshot.
	client.pushRead(serverControlFrame(t, protocol.Control{
		Type:      protocol.TypeStateWatch,
		RequestID: "r-watch",
		Watch:     &protocol.StateWatch{Topics: []string{protocol.TopicSessions}},
	}))
	snap := decodeServerControl(t, client.nextWrite(t))
	if snap.Type != protocol.TypeStateSnapshot || snap.RequestID != "r-watch" {
		t.Fatalf("state.watch initial frame = %+v, want snapshot", snap)
	}

	client.pushReadError(io.EOF)
	if err := waitServerResult(t, done, "wire parity server"); err != nil {
		t.Fatal(err)
	}
}

func TestControlDispatchTerminatesOnSuppressedStreamError(t *testing.T) {
	lc := mustServerTestLifecycle(t, &serverTestCatalog{}, failingServerTestConnector())
	server, err := newClientServer(lc, failingServerTestConnector(), noServiceControl{})
	if err != nil {
		t.Fatal(err)
	}
	// Replace the stream route with one returning errRunEnded (which wraps
	// context.Canceled so clientOperationError suppresses it to nil) and prove
	// Handle still exits the connection loop cleanly.
	server.dispatcher.stream["test.end-stream"] = func(ctx context.Context, _ *clientSession, _ protocol.Control) (bool, bool, error) {
		return true, true, clientOperationError(ctx, "test stream end", errRunEnded)
	}
	client := newServerTestConn()
	done := make(chan error, 1)
	go func() { done <- server.Handle(localServerContext(context.Background()), client) }()

	client.pushRead(serverControlFrame(t, protocol.Control{Type: "test.end-stream", RequestID: "end-1"}))
	if err := waitServerResult(t, done, "suppressed stream error termination"); err != nil {
		t.Fatalf("Handle returned %v, want nil", err)
	}
}
