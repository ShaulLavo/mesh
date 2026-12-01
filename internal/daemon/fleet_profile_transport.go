package daemon

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shaul/mesh/internal/hostprofile"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/transport"
)

type fleetProfileRemoteError struct{ Problem string }

func (e *fleetProfileRemoteError) Error() string { return e.Problem }

func (c *fleetProfileController) acceptProfile(ctx context.Context, request protocol.Control) (protocol.Control, error) {
	peer, ok := transport.Peer(ctx)
	if !ok || c.trusted == nil || !c.trusted(peer.Identity) {
		return protocol.Control{}, errCallerDenied
	}
	if err := validateRequestID(request); err != nil {
		return protocol.Control{}, err
	}
	result, err := c.Put(ctx, request.Context)
	if err != nil {
		return protocol.Control{}, err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return protocol.Control{}, fmt.Errorf("encode fleet profile result: %w", err)
	}
	return protocol.Control{Type: protocol.TypeFleetProfileResult, RequestID: request.RequestID, Context: data}, nil
}

func fleetProfileSender(key ed25519.PrivateKey) func(context.Context, hostprofile.FleetMember, hostprofile.PutRequest, *hostprofile.PutResult) error {
	return func(ctx context.Context, member hostprofile.FleetMember, request hostprofile.PutRequest, result *hostprofile.PutResult) error {
		conn, err := transport.DialOnce(ctx, member.Endpoint, transport.DialOptions{Auth: &transport.Authentication{
			Key: key, ExpectedIdentity: member.ID, Admission: transport.ProfileAdmission,
		}})
		if err != nil {
			return fmt.Errorf("authenticate fleet profile member: %w", err)
		}
		defer func() { _ = conn.Close() }()
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		return deliverFleetProfile(conn, request, result)
	}
}

func deliverFleetProfile(conn transport.Conn, request hostprofile.PutRequest, result *hostprofile.PutResult) error {
	data, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode fleet profile request: %w", err)
	}
	out := protocol.Control{Type: protocol.TypeFleetProfilePut, RequestID: "fleet-profile", Context: data}
	payload, err := out.Encode()
	if err != nil {
		return fmt.Errorf("encode fleet profile control: %w", err)
	}
	if err := conn.WriteFrame(protocol.Frame{Kind: protocol.KindControl, Payload: payload}); err != nil {
		return fmt.Errorf("send fleet profile: %w", err)
	}
	response, err := protocol.ReadControl(conn.ReadFrame, conn.WriteFrame)
	if err != nil {
		return fmt.Errorf("read fleet profile result: %w", err)
	}
	if response.RequestID != out.RequestID {
		return errors.New("fleet profile response has a mismatched request ID")
	}
	switch response.Type {
	case protocol.TypeError:
		return &fleetProfileRemoteError{Problem: response.Message}
	case protocol.TypeFleetProfileResult:
		if err := json.Unmarshal(response.Context, result); err != nil {
			return fmt.Errorf("decode fleet profile result: %w", err)
		}
		return nil
	default:
		return errors.New("unexpected fleet profile response")
	}
}
