package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/shaul/mesh/internal/access"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/transport"
)

type usageReader interface {
	Read(context.Context, func() error) (protocol.UsageReport, error)
	RearmAntigravity(context.Context) error
}

func (s *clientServer) handleUsageControl(ctx context.Context, session *clientSession, request protocol.Control) (protocol.Control, bool, error) {
	if peer, ok := transport.Peer(ctx); ok && peer.Class() != access.FullDevice {
		return protocol.Control{}, true, access.ErrDenied
	}
	if err := grantStillCurrent(ctx); err != nil {
		return protocol.Control{}, true, err
	}
	if s.usageErr != nil {
		return protocol.Control{}, true, s.usageErr
	}
	if s.usage == nil {
		return protocol.Control{}, true, errors.New("usage collector unavailable")
	}
	watched, cancel := session.lookahead.watch(ctx)
	defer cancel()
	admission := context.WithoutCancel(ctx)
	report, err := s.usage.Read(watched, func() error { return grantStillCurrent(admission) })
	if err != nil {
		return protocol.Control{}, true, fmt.Errorf("read usage: %w", err)
	}
	if err := report.Validate(); err != nil {
		return protocol.Control{}, true, fmt.Errorf("prepare usage report: %w", err)
	}
	return protocol.Control{Type: protocol.TypeUsageResult, RequestID: request.RequestID, Usage: &report}, true, nil
}

func (s *clientServer) handleUsageRearm(ctx context.Context, _ *clientSession, request protocol.Control) (protocol.Control, bool, error) {
	if _, remote := transport.Peer(ctx); remote || ctx.Value(localClientKey{}) != true {
		return protocol.Control{}, true, access.ErrDenied
	}
	if s.usageErr != nil {
		return protocol.Control{}, true, s.usageErr
	}
	if s.usage == nil {
		return protocol.Control{}, true, errors.New("usage collector unavailable")
	}
	if err := s.usage.RearmAntigravity(ctx); err != nil {
		return protocol.Control{}, true, fmt.Errorf("rearm Antigravity collection: %w", err)
	}
	return protocol.Control{Type: protocol.TypeOK, RequestID: request.RequestID}, true, nil
}
