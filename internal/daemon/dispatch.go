package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/transport"
)

var (
	errDuplicateControl           = errors.New("daemon: duplicate control handler")
	errInvalidControlRegistration = errors.New("daemon: invalid control registration")
)

// clientSession holds connection-scoped state for one clientServer.Handle loop.
type clientSession struct {
	client       transport.Conn
	relay        *clientRelay
	lookahead    *frameLookahead
	copy         *copyController
	terminalUsed bool
}

// unaryControlHandler serves a request/response control whose reply is encoded
// via protocol.ControlFrames and delivered through writeClientResponse.
// Returning handled=false indicates the optional subsystem is not enabled and
// falls through to errUnknownControl.
type unaryControlHandler func(context.Context, *clientSession, protocol.Control) (protocol.Control, bool, error)

// streamControlHandler serves a control that owns connection lookahead, custom
// synchronous reply ordering, or transitions the stream to another protocol.
// Returning handled=false indicates the optional subsystem is not enabled.
// Returning terminate=true exits the client loop after the handler returns.
type streamControlHandler func(context.Context, *clientSession, protocol.Control) (handled bool, terminate bool, err error)

// controlDispatcher maps each protocol control type to exactly one unary or
// stream-owning handler.
type controlDispatcher struct {
	unary  map[string]unaryControlHandler
	stream map[string]streamControlHandler
}

var (
	executionControlTypes = []string{
		protocol.TypeExecutionCreate,
		protocol.TypeExecutionRequest,
		protocol.TypeExecutionWait,
		protocol.TypeExecutionLogs,
		protocol.TypeExecutionSignal,
		protocol.TypeExecutionKill,
		protocol.TypeExecutionRemove,
		protocol.TypeExecutionInput,
		protocol.TypeExecutionInspect,
		protocol.TypeExecutionResize,
		protocol.TypeExecutionScreen,
		protocol.TypeExecutionList,
		protocol.TypeExecutionRun,
	}
	contextControlTypes = []string{
		protocol.TypeContextOpen,
		protocol.TypeContextGet,
		protocol.TypeContextUpdate,
		protocol.TypeContextList,
		protocol.TypeContextClose,
		protocol.TypeContextReceipt,
	}
	fileControlTypes = []string{
		protocol.TypeFileRead,
		protocol.TypeFileList,
		protocol.TypeFileSearch,
		protocol.TypeFileWrite,
		protocol.TypeFilePatch,
	}
	lifecycleControlTypes = []string{
		protocol.TypeCreate,
		protocol.TypeList,
		protocol.TypeHostRename,
		protocol.TypeHostInfo,
		protocol.TypeLogs,
		protocol.TypeRemove,
		protocol.TypeInspect,
		protocol.TypeSignal,
		protocol.TypeKill,
		protocol.TypeHibernate,
		protocol.TypeRecover,
		protocol.TypeRecoveryRead,
		protocol.TypeRecoveryCommand,
	}
	fleetProfileControlTypes = []string{
		protocol.TypeFleetProfilePut,
		protocol.TypeFleetProfileSync,
	}
	serviceControlTypes = []string{
		protocol.TypeServicePreview,
		protocol.TypeServiceUpsert,
		protocol.TypeServiceLabel,
		protocol.TypeServiceList,
		protocol.TypeServiceDelete,
		protocol.TypeServiceStart,
		protocol.TypeServiceStop,
	}
	wakeControlTypes = []string{
		protocol.TypeWakeConfigure,
		protocol.TypeWakeProbe,
		protocol.TypeWakeSend,
		protocol.TypeWakeRemember,
	}
)

func newControlDispatcher() *controlDispatcher {
	return &controlDispatcher{
		unary:  make(map[string]unaryControlHandler),
		stream: make(map[string]streamControlHandler),
	}
}

func (d *controlDispatcher) ensureUnregistered(kind string) error {
	if kind == "" {
		return fmt.Errorf("%w: empty control type", errInvalidControlRegistration)
	}
	if _, exists := d.unary[kind]; exists {
		return fmt.Errorf("%w %q", errDuplicateControl, kind)
	}
	if _, exists := d.stream[kind]; exists {
		return fmt.Errorf("%w %q", errDuplicateControl, kind)
	}
	return nil
}

func (d *controlDispatcher) registerUnary(kind string, handler unaryControlHandler) error {
	if handler == nil {
		return fmt.Errorf("%w: nil unary handler for %q", errInvalidControlRegistration, kind)
	}
	if err := d.ensureUnregistered(kind); err != nil {
		return err
	}
	d.unary[kind] = handler
	return nil
}

func (d *controlDispatcher) registerUnaryMany(kinds []string, handler unaryControlHandler) error {
	for _, kind := range kinds {
		if err := d.registerUnary(kind, handler); err != nil {
			return err
		}
	}
	return nil
}

func (d *controlDispatcher) registerStream(kind string, handler streamControlHandler) error {
	if handler == nil {
		return fmt.Errorf("%w: nil stream handler for %q", errInvalidControlRegistration, kind)
	}
	if err := d.ensureUnregistered(kind); err != nil {
		return err
	}
	d.stream[kind] = handler
	return nil
}

func (d *controlDispatcher) registerStreamMany(kinds []string, handler streamControlHandler) error {
	for _, kind := range kinds {
		if err := d.registerStream(kind, handler); err != nil {
			return err
		}
	}
	return nil
}

func (d *controlDispatcher) lookupUnary(kind string) (unaryControlHandler, bool) {
	handler, ok := d.unary[kind]
	return handler, ok
}

func (d *controlDispatcher) lookupStream(kind string) (streamControlHandler, bool) {
	handler, ok := d.stream[kind]
	return handler, ok
}

func buildControlDispatcher(s *clientServer) (*controlDispatcher, error) {
	d := newControlDispatcher()
	if err := registerStreamControls(d, s); err != nil {
		return nil, err
	}
	if err := registerUnaryControls(d, s); err != nil {
		return nil, err
	}
	return d, nil
}

func registerStreamControls(d *controlDispatcher, s *clientServer) error {
	registrations := []struct {
		kinds   []string
		handler streamControlHandler
	}{
		{[]string{protocol.TypeUpdateCheck}, s.handleUpdateCheckStream},
		{executionControlTypes, s.handleExecutionStream},
		{contextControlTypes, s.handleExecutionStream},
		{fileControlTypes, s.handleFilesStream},
		{[]string{protocol.TypeStateWatch}, s.handleStateWatchStream},
	}
	for _, reg := range registrations {
		if err := d.registerStreamMany(reg.kinds, reg.handler); err != nil {
			return err
		}
	}
	return nil
}

func registerUnaryControls(d *controlDispatcher, s *clientServer) error {
	registrations := []struct {
		kinds   []string
		handler unaryControlHandler
	}{
		{[]string{protocol.TypeCopyRequest}, handleCopyControl},
		{[]string{protocol.TypeHostMetrics}, s.handleMetricsControl},
		{[]string{protocol.TypeUsageRead}, s.handleUsageControl},
		{[]string{protocol.TypeUsageRearm}, s.handleUsageRearm},
		{lifecycleControlTypes, adaptControlHandler(func() controlHandler { return s.lifecycle })},
		{[]string{protocol.TypeAppRequest}, adaptControlHandler(func() controlHandler { return s.apps })},
		{[]string{protocol.TypeFleetHosts}, adaptControlHandler(func() controlHandler { return s.fleet })},
		{fleetProfileControlTypes, adaptControlHandler(func() controlHandler { return s.fleetProfile })},
		{[]string{protocol.TypeHostContext}, adaptControlHandler(func() controlHandler { return s.context })},
		{serviceControlTypes, adaptControlHandler(func() controlHandler { return s.services })},
		{wakeControlTypes, adaptControlHandler(func() controlHandler {
			if s.wake == nil {
				return nil
			}
			return s.wake
		})},
	}
	for _, reg := range registrations {
		if err := d.registerUnaryMany(reg.kinds, reg.handler); err != nil {
			return err
		}
	}
	return nil
}

func adaptControlHandler(resolve func() controlHandler) unaryControlHandler {
	return func(ctx context.Context, _ *clientSession, request protocol.Control) (protocol.Control, bool, error) {
		handler := resolve()
		if handler == nil {
			return protocol.Control{}, false, nil
		}
		return handler.HandleControl(ctx, request)
	}
}

func handleCopyControl(ctx context.Context, session *clientSession, request protocol.Control) (protocol.Control, bool, error) {
	return session.copy.HandleControl(ctx, request)
}

func (s *clientServer) handleMetricsControl(ctx context.Context, _ *clientSession, request protocol.Control) (protocol.Control, bool, error) {
	if s.metrics == nil {
		return protocol.Control{}, false, nil
	}
	response, err := s.readMetricsControl(ctx, request)
	return response, true, err
}

func (s *clientServer) handleUpdateCheckStream(ctx context.Context, session *clientSession, request protocol.Control) (bool, bool, error) {
	if err := serveUpdateCheck(ctx, session.relay, s.localUpdates, request); err != nil {
		return true, true, clientOperationError(ctx, "reply to local update check", err)
	}
	return true, false, nil
}

func (s *clientServer) handleExecutionStream(ctx context.Context, session *clientSession, request protocol.Control) (bool, bool, error) {
	if err := s.replyExecution(ctx, session.relay, session.lookahead, request); err != nil {
		return true, true, clientOperationError(ctx, "reply to execution request", err)
	}
	return true, false, nil
}

func (s *clientServer) handleFilesStream(ctx context.Context, session *clientSession, request protocol.Control) (bool, bool, error) {
	if s.files == nil {
		return false, false, nil
	}
	if err := s.replyFiles(ctx, session.relay, session.lookahead, request); err != nil {
		return true, true, clientOperationError(ctx, "reply to file request", err)
	}
	return true, false, nil
}

func (s *clientServer) handleStateWatchStream(ctx context.Context, session *clientSession, request protocol.Control) (bool, bool, error) {
	if s.state == nil {
		return false, false, nil
	}
	if session.terminalUsed {
		if err := writeClientRequestError(session.relay, request, errWatchMode); err != nil {
			return true, true, err
		}
		return true, false, nil
	}
	return true, true, s.transitionState(ctx, session.client, request, session.relay)
}

func (s *clientServer) handleFrame(ctx context.Context, session *clientSession, frame protocol.Frame) (bool, error) {
	handled, requestErr := session.relay.HandleFrame(ctx, frame)
	if handled {
		if requestErr == nil {
			session.terminalUsed = true
			return false, nil
		}
		operation := fmt.Sprintf("report client request error %v", requestErr)
		return writeOrWrapClientError(ctx, session.relay, requestMetadata(frame), requestErr, operation)
	}
	request, err := protocol.DecodeControl(frame.Payload)
	if err != nil {
		decodeErr := fmt.Errorf("daemon: decode lifecycle control: %w", err)
		return writeOrWrapClientError(ctx, session.relay, request, decodeErr, "report lifecycle decode error")
	}
	return s.dispatchControl(ctx, session, request)
}

func (s *clientServer) dispatchControl(ctx context.Context, session *clientSession, request protocol.Control) (bool, error) {
	if err := rejectStrayCaller(request); err != nil {
		return writeOrWrapClientError(ctx, session.relay, request, err, "report stray application caller")
	}
	if stream, ok := s.dispatcher.lookupStream(request.Type); ok {
		handled, terminate, err := stream(ctx, session, request)
		if handled {
			return terminate, err
		}
	}
	if request.Type == protocol.TypeCopyRequest || request.Type == protocol.TypeHostMetrics {
		return s.dispatchPreLifecycleUnary(ctx, session, request)
	}
	if request.HumanSessionOnly && s.lifecycle != nil {
		response, handled, requestErr := s.lifecycle.HandleControl(ctx, request)
		if handled || requestErr != nil {
			return s.writeUnaryOutcome(ctx, session, request, response, requestErr)
		}
	}
	return s.dispatchUnary(ctx, session, request)
}

func (s *clientServer) dispatchPreLifecycleUnary(ctx context.Context, session *clientSession, request protocol.Control) (bool, error) {
	if unary, ok := s.dispatcher.lookupUnary(request.Type); ok {
		response, handled, requestErr := unary(ctx, session, request)
		if handled || requestErr != nil {
			return s.writeUnaryOutcome(ctx, session, request, response, requestErr)
		}
	}
	if request.HumanSessionOnly && s.lifecycle != nil {
		response, handled, requestErr := s.lifecycle.HandleControl(ctx, request)
		if handled || requestErr != nil {
			return s.writeUnaryOutcome(ctx, session, request, response, requestErr)
		}
	}
	return s.writeUnknownControl(ctx, session, request)
}

func (s *clientServer) dispatchUnary(ctx context.Context, session *clientSession, request protocol.Control) (bool, error) {
	if unary, ok := s.dispatcher.lookupUnary(request.Type); ok {
		response, handled, requestErr := unary(ctx, session, request)
		if handled || requestErr != nil {
			return s.writeUnaryOutcome(ctx, session, request, response, requestErr)
		}
	}
	return s.writeUnknownControl(ctx, session, request)
}

func (s *clientServer) writeUnknownControl(ctx context.Context, session *clientSession, request protocol.Control) (bool, error) {
	unknownErr := fmt.Errorf("%w %q", errUnknownControl, request.Type)
	operation := fmt.Sprintf("report unknown control %q", request.Type)
	return writeOrWrapClientError(ctx, session.relay, request, unknownErr, operation)
}

func (s *clientServer) writeUnaryOutcome(ctx context.Context, session *clientSession, request, response protocol.Control, requestErr error) (bool, error) {
	if requestErr != nil {
		operation := fmt.Sprintf("report %s error %v", request.Type, requestErr)
		return writeOrWrapClientError(ctx, session.relay, request, requestErr, operation)
	}
	responseFrames, err := protocol.ControlFrames(response)
	if err != nil {
		operation := fmt.Sprintf("report %s encoding error", request.Type)
		return writeOrWrapClientError(ctx, session.relay, request, err, operation)
	}
	if err := writeClientResponse(ctx, session.client, session.relay, responseFrames, response, replyAdmission(ctx, request.Type)); err != nil {
		return true, clientOperationError(ctx, fmt.Sprintf("write %s response", request.Type), err)
	}
	return false, nil
}

func writeOrWrapClientError(ctx context.Context, relay *clientRelay, request protocol.Control, requestErr error, operation string) (bool, error) {
	if err := writeClientRequestError(relay, request, requestErr); err != nil {
		return true, clientOperationError(ctx, operation, err)
	}
	return false, nil
}
