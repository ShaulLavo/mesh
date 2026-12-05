package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/update/local"
)

var ErrUpgradeRestart = errors.New("restart Mesh daemon after installing an update")

const UpgradeRestartStatus = 75

func updateHealthSnapshot(ready func() bool) func() protocol.HostInfo {
	build := release.Current()
	return func() protocol.HostInfo {
		isReady := ready()
		return protocol.HostInfo{Build: &build, Ready: &isReady}
	}
}

func localUpdater(stateDir string, ready func() bool) *local.Updater {
	executable, err := os.Executable()
	if err != nil {
		return nil
	}
	managed, err := local.ManagedExecutable(executable)
	if err != nil || managed == "" {
		return nil
	}
	return local.New(stateDir, managed, release.Current(), ready)
}

func serveUpdateCheck(ctx context.Context, relay *clientRelay, updater *local.Updater, request protocol.Control) error {
	response, err := updateCheckResponse(ctx, updater, request)
	if err != nil {
		return writeClientRequestError(relay, request, err)
	}
	payload, err := response.Encode()
	if err != nil {
		return fmt.Errorf("encode update reply: %w", err)
	}
	if err := relay.writeResponse(ctx, protocol.Frame{Kind: protocol.KindControl, Payload: payload}); err != nil {
		return err
	}
	updater.Request()
	return nil
}

func updateCheckResponse(ctx context.Context, updater *local.Updater, request protocol.Control) (protocol.Control, error) {
	if ctx.Value(localClientKey{}) != true {
		return protocol.Control{}, errors.New("request an update from the daemon's local socket")
	}
	if err := validateRequestID(request); err != nil {
		return protocol.Control{}, err
	}
	if updater == nil {
		return protocol.Control{}, errors.New("this Mesh daemon has no managed executable to update")
	}
	if err := updater.CanRequest(); err != nil {
		return protocol.Control{}, fmt.Errorf("request Mesh update: %w", err)
	}
	return protocol.Control{Type: protocol.TypeUpdateScheduled, RequestID: request.RequestID}, nil
}
