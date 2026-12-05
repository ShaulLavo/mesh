package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/coder/websocket"

	"github.com/shaul/mesh/internal/access"
	"github.com/shaul/mesh/internal/closelog"
	"github.com/shaul/mesh/internal/hostmetrics"
	"github.com/shaul/mesh/internal/machinename"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/update/local"
	"github.com/shaul/mesh/internal/updategate"
	"github.com/shaul/mesh/internal/usage"
)

// clientServer dispatches frames for each disposable client connection. Its
// lifecycle and worker dependencies are safe to share across clients.
type clientServer struct {
	access       *accessReader
	state        *stateBroker
	metrics      *hostmetrics.Sampler
	lifecycle    *lifecycle
	workers      WorkerConnector
	services     controlHandler
	wake         *wakeController
	localUpdates *local.Updater
	apps         controlHandler
	fleet        controlHandler
	context      controlHandler
	files        controlHandler
	fleetProfile controlHandler
	dispatcher   *controlDispatcher
	usage        *usage.Store
	usageErr     error
}

type controlHandler interface {
	HandleControl(context.Context, protocol.Control) (protocol.Control, bool, error)
}

func newClientServer(lifecycle *lifecycle, workers WorkerConnector, services controlHandler) (*clientServer, error) {
	if lifecycle == nil {
		return nil, fmt.Errorf("daemon: nil client lifecycle")
	}
	if workers == nil {
		return nil, fmt.Errorf("daemon: nil client worker connector")
	}
	if services == nil {
		return nil, fmt.Errorf("daemon: nil service controller")
	}
	scopedServices, _ := services.(accessServices)
	server := &clientServer{
		access:    &accessReader{lifecycle: lifecycle, services: scopedServices, slots: make(chan struct{}, 16)},
		lifecycle: lifecycle,
		workers:   workers,
		services:  services,
	}
	dispatcher, err := buildControlDispatcher(server)
	if err != nil {
		return nil, err
	}
	server.dispatcher = dispatcher
	return server, nil
}

// Handle serves one client until it disconnects or ctx is cancelled. This is
// the sole reader; clientRelay only owns worker readers.
func (s *clientServer) Handle(ctx context.Context, conn transport.Conn) (resultErr error) {
	if ctx == nil {
		return fmt.Errorf("daemon: nil client context")
	}
	if conn == nil {
		return fmt.Errorf("daemon: nil client connection")
	}

	if peer, ok := transport.Peer(ctx); ok && peer.Class() == access.Scoped {
		return s.serveScoped(ctx, conn, peer.Binding())
	}
	if _, ok := transport.Peer(ctx); !ok && ctx.Value(localClientKey{}) != true {
		return access.ErrDenied
	}
	session := &clientSession{
		client:    conn,
		relay:     newClientRelay(conn, s.workers, s.lifecycle.operationTimeout),
		lookahead: newFrameLookahead(conn),
		copy:      newCopyController(),
	}
	stopCancellation := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		stopCancellation()
		resultErr = errors.Join(resultErr, session.close())
	}()

	return s.serveSession(ctx, session)
}

func (session *clientSession) close() error {
	var err error
	if closeErr := session.copy.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("daemon: close copy transfer: %w", closeErr))
	}
	if closeErr := session.relay.Close(); closeErr != nil && !onlyNormalClientErrors(closeErr) {
		err = errors.Join(err, fmt.Errorf("daemon: close client relay: %w", closeErr))
	}
	return err
}

func (s *clientServer) serveSession(ctx context.Context, session *clientSession) error {
	for {
		frame, err := session.lookahead.read()
		if err != nil {
			logClientStreamClose(ctx, session.terminalUsed, err)
			return clientOperationError(ctx, "read client frame", err)
		}
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		terminate, err := s.handleFrame(ctx, session, frame)
		if err != nil || terminate {
			return err
		}
	}
}

func logClientStreamClose(ctx context.Context, attached bool, err error) {
	if attached || !onlyNormalClientErrors(err) {
		closelog.Printf("daemon: stage=client-stream-read classification=terminal attached=%t context=%v error=%q", attached, ctx.Err(), err)
	}
}

func writeClientResponse(ctx context.Context, conn transport.Conn, relay *clientRelay, frames []protocol.Frame, response protocol.Control, admit func() error) error {
	if len(frames) == 1 {
		return relay.enqueueAdmittedResponse(frames[0], admit)
	}
	write := func(frame protocol.Frame) error { return relay.writeResponse(ctx, frame) }
	for i, frame := range frames {
		if err := continueClientCatalog(conn.ReadFrame, write, response, i); err != nil {
			return err
		}
		if err := relay.writeResponse(ctx, frame); err != nil {
			return err
		}
	}
	return nil
}

func continueClientCatalog(read func() (protocol.Frame, error), write func(protocol.Frame) error, response protocol.Control, page int) error {
	err := protocol.AwaitCatalogContinuation(read, response, page)
	if err == nil {
		return nil
	}
	frame, encodeErr := encodeClientControl(protocol.Control{Type: protocol.TypeError, RequestID: response.RequestID, Message: err.Error()})
	if encodeErr != nil {
		return errors.Join(err, encodeErr)
	}
	return errors.Join(err, write(frame))
}

func requestMetadata(frame protocol.Frame) protocol.Control {
	if frame.Kind == protocol.KindControl {
		request, _ := protocol.DecodeControl(frame.Payload)
		return request
	}
	return protocol.Control{SessionID: frame.Session.String()}
}

func writeClientRequestError(relay *clientRelay, request protocol.Control, requestErr error) error {
	response := clientRequestError(request, requestErr)
	frame, err := encodeClientControl(response)
	if err != nil {
		return fmt.Errorf("daemon: encode client error response: %w", err)
	}
	if err := relay.enqueueResponse(frame); err != nil {
		return fmt.Errorf("daemon: write client error response: %w", err)
	}
	return nil
}

func clientRequestError(request protocol.Control, requestErr error) protocol.Control {
	response := protocol.Control{
		Type:      protocol.TypeError,
		RequestID: request.RequestID,
		SessionID: request.SessionID,
		ErrorCode: clientErrorCode(requestErr),
		Message:   requestErr.Error(),
	}
	var accepted *executionError
	if errors.As(requestErr, &accepted) {
		response.ExecutionReceipt = accepted.receipt
		response.ExecutionPage = accepted.page
		response.ExecutionDelivery = accepted.delivery
		response.ErrorCode = executionCode(requestErr)
	}
	return response
}

var errUnknownControl = errors.New("daemon: unknown control")

func clientErrorCode(err error) string {
	if code := executionOutputCode(err); code != "" {
		return code
	}
	var invalid *protocol.ExecutionValidationError
	if errors.As(err, &invalid) {
		return executionUsageInvalidCode
	}
	if errors.Is(err, errUnknownControl) {
		return protocol.ErrorCodeUnknownControl
	}
	if errors.Is(err, errWatchLimit) {
		return protocol.ErrorCodeWatchLimit
	}
	if errors.Is(err, updategate.ErrUpdating) {
		return "update.in_progress"
	}
	if errors.Is(err, recovery.ErrUncertain) {
		return protocol.ErrorCodeRecoveryUncertain
	}
	if errors.Is(err, recovery.ErrSourceLive) {
		return executionUsageInvalidCode
	}
	if errors.Is(err, errAccessNotFound) {
		return errAccessNotFound.Error()
	}
	switch {
	case errors.Is(err, machinename.ErrRevision):
		return "host.name_revision"
	case errors.Is(err, machinename.ErrTarget):
		return "host.name_target"
	default:
		return ""
	}
}

func encodeClientControl(message protocol.Control) (protocol.Frame, error) {
	payload, err := message.Encode()
	if err != nil {
		return protocol.Frame{}, fmt.Errorf("daemon: encode %s response: %w", message.Type, err)
	}
	return protocol.Frame{Kind: protocol.KindControl, Payload: payload}, nil
}

func clientOperationError(ctx context.Context, operation string, err error) error {
	if ctx.Err() != nil || onlyNormalClientErrors(err) {
		return nil
	}
	return fmt.Errorf("daemon: %s: %w", operation, err)
}

func onlyNormalClientErrors(err error) bool {
	if err == nil {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !onlyNormalClientErrors(child) {
				return false
			}
		}
		return true
	}
	if unwrapped := errors.Unwrap(err); unwrapped != nil {
		return onlyNormalClientErrors(unwrapped)
	}
	if err == io.EOF || err == io.ErrClosedPipe || err == net.ErrClosed || err == transport.ErrClosed || err == context.Canceled || err == context.DeadlineExceeded {
		return true
	}
	status := websocket.CloseStatus(err)
	return status == websocket.StatusNormalClosure || status == websocket.StatusGoingAway
}

func (s *clientServer) readMetricsControl(ctx context.Context, request protocol.Control) (protocol.Control, error) {
	if err := validateRequestID(request); err != nil {
		return protocol.Control{}, err
	}
	readCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	metrics, err := s.metrics.Read(readCtx)
	if err != nil {
		return protocol.Control{}, fmt.Errorf("daemon: host metrics: %w", err)
	}
	return protocol.Control{Type: protocol.TypeHostMetricsResult, RequestID: request.RequestID, Metrics: &metrics}, nil
}

func (s *clientServer) transitionState(ctx context.Context, client transport.Conn, request protocol.Control, relay *clientRelay) error {
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := relay.drainWriter(writeCtx)
	cancel()
	if err != nil {
		return err
	}
	return s.serveState(ctx, client, request)
}
