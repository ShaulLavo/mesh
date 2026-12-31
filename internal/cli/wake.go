package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	meshdaemon "github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/wake"
	"github.com/shaul/mesh/internal/wakeclient"
)

const wakeConnectTimeout = wakeclient.Timeout

const wakeIntentTimeout = wakeConnectTimeout + 4*remoteConnectTimeout

func newWakeClient() (*wakeclient.Client, error) {
	stateDir, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	return wakeclient.New(stateDir, wakeclient.Options{Endpoints: configuredWakeEndpoints, PeerIdentity: configuredWakeIdentity})
}

func configuredWakeIdentity(_ context.Context, endpoint string) (string, error) {
	hosts, err := LoadHosts()
	if err != nil {
		return "", err
	}
	for _, host := range hosts {
		if host.Endpoint == endpoint {
			return host.MeshIdentity, nil
		}
	}
	return "", errors.New("wake peer is absent from the pinned host book")
}

func configuredWakeEndpoints(context.Context) ([]string, error) {
	hosts, err := LoadHosts()
	if err != nil {
		return nil, err
	}
	endpoints := make([]string, len(hosts))
	for i, host := range hosts {
		endpoints[i] = host.Endpoint
	}
	return endpoints, nil
}

func wakeTarget(host HostRecord) wakeclient.Target {
	return wakeclient.Target{ID: host.ID, Name: host.MachineName, Endpoint: host.Endpoint}
}

// wakeHost wakes the machine whose identity is stored for the host. A name has
// to belong to that machine alone among all known ones, this one included. A
// sleeping machine can't confirm it, so a caller that got here by name checks
// it on the first answer, before it does anything else there.
func (a *application) wakeHost(ctx context.Context, host HostRecord, output io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, wakeConnectTimeout)
	defer cancel()
	if err := confirmSleepingTarget(ctx, host); err != nil {
		return err
	}
	if a.dependencies.Wake != nil {
		return a.dependencies.Wake(ctx, host)
	}
	client, err := newWakeClient()
	if err != nil {
		return err
	}
	result, err := client.Wake(ctx, wakeTarget(host))
	if err != nil {
		return fmt.Errorf("wake host %s: %w", HostLabel(host), err)
	}
	if err := acceptWokenTarget(ctx, host, result.Reply); err != nil {
		return err
	}
	if result.AlreadyOnline {
		_, err = fmt.Fprintf(output, "%s is already online\n", a.privacy.Value("host", HostLabel(host)))
		return err
	}
	_, err = fmt.Fprintf(output, "wake packet for %s sent by %s\n", a.privacy.Value("host", HostLabel(host)), a.privacy.Value("host", result.Sender))
	return err
}

// confirmSleepingTarget checks a name with what this machine knows by itself.
func confirmSleepingTarget(ctx context.Context, host HostRecord) error {
	if host.targetName == "" {
		return nil
	}
	stateDir, err := paths.StateDir()
	if err != nil {
		return fmt.Errorf("locate own naming state: %w", err)
	}
	owner, err := localNameRecord(ctx, stateDir)
	if err != nil {
		return err
	}
	return confirmTargetName(host, owner)
}

// acceptWokenTarget keeps the name from the first answer and checks it.
func acceptWokenTarget(ctx context.Context, host HostRecord, reply protocol.Control) error {
	if host.targetName == "" {
		return nil
	}
	if err := validateNameEnvelope(reply); err != nil {
		return err
	}
	if err := rememberHostName(ctx, host, *reply.Host); err != nil {
		return err
	}
	return verifyNamedTarget(ctx, host, *reply.Host)
}

func (a *application) intentDialer(output io.Writer) HostDialer {
	return func(ctx context.Context, host HostRecord) (transport.Conn, error) {
		probeCtx, cancel := context.WithTimeout(ctx, remoteConnectTimeout)
		conn, err := a.dependencies.DialHost(probeCtx, host)
		cancel()
		if err == nil || ctx.Err() != nil {
			return conn, err
		}
		// Present each part before the join: a later classifier sees only the
		// first presented failure and passes the join through whole.
		if wakeErr := a.wakeHost(ctx, host, output); wakeErr != nil {
			return nil, errors.Join(presentJoinPart(host, err), presentJoinPart(host, wakeErr))
		}
		connectCtx, connectCancel := context.WithTimeout(ctx, remoteConnectTimeout)
		defer connectCancel()
		return a.dependencies.DialHost(connectCtx, host)
	}
}

func recoverHost(ctx context.Context, host HostRecord) error {
	client, err := newWakeClient()
	if err != nil {
		return err
	}
	return client.Recover(ctx, wakeTarget(host))
}

// rememberWakeGrant is replaceable so a test can mark this step, after real
// verification, as the point where host setup expires.
var rememberWakeGrant = cacheWakeGrant

func cacheWakeGrant(ctx context.Context, grant *wake.Grant) {
	if grant == nil {
		return
	}
	stateDir, err := paths.StateDir()
	if err != nil {
		return
	}
	cache, err := wake.NewCache(stateDir)
	if err != nil {
		return
	}
	// Wake caching must not make an otherwise usable terminal unavailable.
	cacheCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_ = cache.PutContext(cacheCtx, *grant)
}

func (a *application) configureWakeCommand(allowed bool) *cobra.Command {
	verb := "deny"
	short := "Stop allowing Mesh machines to wake this host"
	if allowed {
		verb = "allow"
		short = "Allow Mesh machines to wake this host"
	}
	return &cobra.Command{
		Use: verb, Short: short, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.configureWake(cmd, allowed)
		},
	}
}

func (a *application) configureWake(cmd *cobra.Command, allowed bool) error {
	stateDir, err := paths.StateDir()
	if err != nil {
		return err
	}
	requestID, err := newDaemonRequestID()
	if err != nil {
		return err
	}
	// Configure the hardware before the grant exists. A grant is a promise that
	// this host wakes, so it must never outrun the NIC that has to honour it.
	var armed wake.ArmState
	var wired bool
	if allowed {
		if armed, wired, err = a.dependencies.ArmWake(cmd.Context(), cmd.ErrOrStderr(), true); err != nil {
			return err
		}
	}
	response, err := requestWakePermission(cmd.Context(), stateDir, requestID, allowed)
	if err != nil && wired {
		return errors.Join(printWakeNotes(cmd.ErrOrStderr(), armed),
			fmt.Errorf("waking is on for %s, but its permission is not confirmed: %w. Run mesh wake allow again, or mesh wake deny to turn waking off", armed.Device, err))
	}
	if err != nil {
		return err
	}
	if !allowed {
		if _, err = fmt.Fprintln(cmd.OutOrStdout(), "Wake permission disabled on this host"); err != nil {
			return err
		}
		return a.disarmRevoked(cmd)
	}
	if !wired || response.WakeGrant == nil || !response.WakeGrant.Enabled || response.WakeGrant.NIC == nil {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "Wake permission saved; waking is unavailable until a wired network is discovered")
		return err
	}
	if err := describeWakeState(cmd.ErrOrStderr(), armed); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Mesh machines may now wake this host on %s\n", armed.Device)
	return err
}

func requestWakePermission(ctx context.Context, stateDir, requestID string, allowed bool) (protocol.Control, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	response, err := daemonControlRequest(ctx, meshdaemon.SocketPath(stateDir), protocol.Control{
		Type: protocol.TypeWakeConfigure, RequestID: requestID, WakeAllowed: &allowed,
	})
	if err != nil {
		return protocol.Control{}, err
	}
	if response.Type == protocol.TypeError {
		return protocol.Control{}, daemonResponseError("configure wake permission", response.Message, response.ErrorCode)
	}
	if response.Type != protocol.TypeWakeConfigured {
		return protocol.Control{}, errors.New("daemon returned an unexpected wake configuration response")
	}
	rememberWakeGrant(ctx, response.WakeGrant)
	return response, nil
}

// disarmRevoked turns waking off once its permission is gone. A card that still
// wakes is not unsafe then, but it isn't what the user asked for.
func (a *application) disarmRevoked(cmd *cobra.Command) error {
	state, _, err := a.dependencies.ArmWake(cmd.Context(), cmd.ErrOrStderr(), false)
	if notesErr := printWakeNotes(cmd.ErrOrStderr(), state); notesErr != nil {
		return notesErr
	}
	if err != nil {
		return fmt.Errorf("wake permission is revoked, but this machine may still wake: %w", err)
	}
	return nil
}
