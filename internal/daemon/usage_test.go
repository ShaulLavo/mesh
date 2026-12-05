package daemon

import (
	"context"
	"errors"
	"github.com/shaul/mesh/internal/access"
	"github.com/shaul/mesh/internal/identity"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

type usageReaderFunc func(context.Context, func() error) (protocol.UsageReport, error)

func (f usageReaderFunc) Read(ctx context.Context, admit func() error) (protocol.UsageReport, error) {
	return f(ctx, admit)
}

func (f usageReaderFunc) RearmAntigravity(_ context.Context) error {
	return errors.New("unexpected rearm during read")
}

func TestUsageDisconnectCancelsOnlyTheWaitingConnection(t *testing.T) {
	entered := make(chan struct{}, 2)
	settled := make(chan struct{})
	first, second := newRelayTestConn(), newRelayTestConn()
	defer func() { _ = first.Close(); _ = second.Close() }()
	server := &clientServer{usage: usageReaderFunc(func(ctx context.Context, _ func() error) (protocol.UsageReport, error) {
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			return protocol.UsageReport{}, ctx.Err()
		case <-settled:
			return protocol.UsageReport{SchemaVersion: 1, CollectorID: "collector", GeneratedAt: time.Now().UTC(),
				Sources: []protocol.UsageSource{}, Accounts: []protocol.UsageAccount{}}, nil
		}
	})}
	request := protocol.Control{Type: protocol.TypeUsageRead, RequestID: "usage"}
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, _, err := server.handleUsageControl(t.Context(), &clientSession{lookahead: newFrameLookahead(first)}, request)
		firstDone <- err
	}()
	go func() {
		_, _, err := server.handleUsageControl(t.Context(), &clientSession{lookahead: newFrameLookahead(second)}, request)
		secondDone <- err
	}()
	waitRelaySignal(t, entered, "first usage waiter entered")
	waitRelaySignal(t, entered, "second usage waiter entered")
	_ = first.Close()
	select {
	case err := <-firstDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("disconnect was not cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disconnected usage waiter did not exit")
	}
	close(settled)
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("remaining usage waiter did not receive report")
	}
}

func TestFullDeviceCannotRearmAntigravityOverMesh(t *testing.T) {
	state := compactSocketTempDir(t)
	host, _, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	_, remote := bindExecutionFixtureGrant(t, state, host.ID)
	server := &clientServer{usageErr: errors.New("local rearm handler was reached")}
	_, _, err = server.handleUsageRearm(remote, nil, protocol.Control{Type: protocol.TypeUsageRearm})
	if !errors.Is(err, access.ErrDenied) {
		t.Fatalf("remote full-device grant reached collector rearm: %v", err)
	}
}
