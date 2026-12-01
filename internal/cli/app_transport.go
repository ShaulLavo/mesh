package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	appspkg "github.com/shaul/mesh/internal/apps"
	"github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/sshd"
	"golang.org/x/crypto/ssh"
)

type AppRequestFunc func(context.Context, string, appspkg.Request) (appspkg.Result, error)
type appSSHReply struct {
	Result appspkg.Result `json:"result"`
	Error  string         `json:"error,omitempty"`
}
type appTransport struct {
	request   func(context.Context, appspkg.Request) (appspkg.Result, error)
	reconnect func(context.Context) error
	close     func() error
}

// appRPCError wraps a definite application/daemon rejection returned in a valid
// RPC reply (non-retryable unless it reports transient ErrUnavailable).
type appRPCError struct {
	msg string
}

func (e appRPCError) Error() string { return e.msg }

// appTransportError marks a broken connection or lost reply where the remote
// outcome may have committed and an idempotent RequestToken may safely replay.
type appTransportError struct {
	err error
}

func (e appTransportError) Error() string { return e.err.Error() }
func (e appTransportError) Unwrap() error { return e.err }

const (
	appMutationReplayAttempts = 3
	appMutationReplayDelay    = 100 * time.Millisecond
)

func isUnavailableMutationError(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr appRPCError
	if errors.As(err, &rpcErr) {
		return strings.Contains(rpcErr.msg, appspkg.ErrUnavailable.Error())
	}
	return errors.Is(err, appspkg.ErrUnavailable) || strings.Contains(err.Error(), appspkg.ErrUnavailable.Error())
}

func isReplayableMutationError(action string, err error) bool {
	if err == nil {
		return false
	}
	if isUnavailableMutationError(err) {
		return true
	}
	// Never re-execute an update across a daemon crash or dropped socket:
	// an interrupted update may have been running --setup and must fail loudly.
	if action == appVerbUpdate {
		return false
	}
	var rpcErr appRPCError
	if errors.As(err, &rpcErr) {
		return false
	}
	var transportErr appTransportError
	if errors.As(err, &transportErr) {
		return true
	}
	var exitMissing *ssh.ExitMissingError
	if errors.As(err, &exitMissing) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNREFUSED)
}

func (t appTransport) requestIdempotent(ctx context.Context, r appspkg.Request) (appspkg.Result, error) {
	if r.RequestToken == "" {
		return t.request(ctx, r)
	}
	var lastErr error
	for attempt := range appMutationReplayAttempts {
		if err := ctx.Err(); err != nil {
			return appspkg.Result{}, fmt.Errorf("app request canceled: %w", err)
		}
		res, err := t.request(ctx, r)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !isReplayableMutationError(r.Action, err) || attempt == appMutationReplayAttempts-1 {
			return appspkg.Result{}, err
		}
		if err := waitReplayDelay(ctx, appMutationReplayDelay*time.Duration(attempt+1)); err != nil {
			return appspkg.Result{}, err
		}
		if recErr := t.reconnectForReplay(ctx); recErr != nil {
			lastErr = recErr
		}
	}
	return appspkg.Result{}, lastErr
}

func (t appTransport) reconnectForReplay(ctx context.Context) error {
	if t.reconnect == nil {
		return nil
	}
	return t.reconnect(ctx)
}

func waitReplayDelay(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait for app replay: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func (a *application) openApps(ctx context.Context, hostID string, port uint16) (appTransport, error) {
	if a.dependencies.AppRequest != nil {
		return appTransport{
			request: func(ctx context.Context, r appspkg.Request) (appspkg.Result, error) {
				return a.dependencies.AppRequest(ctx, hostID, r)
			},
			close: func() error { return nil },
		}, nil
	}
	stateDir, err := paths.StateDir()
	if err != nil {
		return appTransport{}, err
	}
	if hostID == "local" {
		socket := daemon.SocketPath(stateDir)
		return appTransport{
			request: func(ctx context.Context, r appspkg.Request) (appspkg.Result, error) {
				return localAppRequest(ctx, socket, r)
			},
			close: func() error { return nil },
		}, nil
	}
	hosts, err := LoadHosts()
	if err != nil {
		return appTransport{}, err
	}
	host, err := resolveHostTarget(hosts, hostID)
	if err != nil {
		return appTransport{}, err
	}
	if err := verifyNamedHost(ctx, host, a.dependencies.DialControl); err != nil {
		return appTransport{}, err
	}
	var mu sync.Mutex
	client, err := dialMeshSSH(ctx, host, stateDir, port)
	if err != nil {
		return appTransport{}, err
	}
	return appTransport{
		request: func(ctx context.Context, r appspkg.Request) (appspkg.Result, error) {
			mu.Lock()
			c := client
			mu.Unlock()
			return remoteAppRequest(ctx, c, r)
		},
		reconnect: func(ctx context.Context) error {
			fresh, err := dialMeshSSH(ctx, host, stateDir, port)
			if err != nil {
				return err
			}
			mu.Lock()
			old := client
			client = fresh
			mu.Unlock()
			if old != nil {
				_ = old.Close()
			}
			return nil
		},
		close: func() error {
			mu.Lock()
			c := client
			client = nil
			mu.Unlock()
			if c == nil {
				return nil
			}
			return c.Close()
		},
	}, nil
}

func localAppRequest(ctx context.Context, socket string, r appspkg.Request) (appspkg.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	data, err := json.Marshal(r)
	if err != nil {
		return appspkg.Result{}, err
	}
	id, err := newDaemonRequestID()
	if err != nil {
		return appspkg.Result{}, err
	}
	response, err := daemonControlRequest(ctx, socket, protocol.Control{Type: protocol.TypeAppRequest, RequestID: id, App: data})
	if err != nil {
		return appspkg.Result{}, appTransportError{err: err}
	}
	if response.Type == protocol.TypeError {
		return appspkg.Result{}, appRPCError{msg: safeRemoteText(response.Message)}
	}
	if response.Type != protocol.TypeAppResult {
		return appspkg.Result{}, appTransportError{err: errors.New("unexpected app response from daemon")}
	}
	var result appspkg.Result
	if err = json.Unmarshal(response.App, &result); err != nil {
		return appspkg.Result{}, appTransportError{err: fmt.Errorf("decode app response: %w", err)}
	}
	return result, nil
}

func (a sshApplication) runApp(ctx context.Context, client sshd.Session) (int, error) {
	if client.AppInput == nil {
		return 1, errors.New("app RPC has no input stream")
	}
	decoder := json.NewDecoder(io.LimitReader(client.AppInput, appspkg.ChunkSize*2))
	decoder.DisallowUnknownFields()
	var request appspkg.Request
	if err := decoder.Decode(&request); err != nil {
		return 1, fmt.Errorf("decode app request: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return 1, errors.New("app RPC requires one JSON request")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	result, err := localAppRequest(ctx, a.socket, request)
	reply := appSSHReply{Result: result}
	if err != nil {
		reply.Error = safeRemoteText(err.Error())
	}
	if err = json.NewEncoder(client.Out).Encode(reply); err != nil {
		return 1, err
	}
	return 0, nil
}

func meshSSHHostKeyCallback(expected string) (ssh.HostKeyCallback, error) {
	key, err := base64.RawURLEncoding.DecodeString(expected)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("SSH requires the adopted host's pinned Mesh identity")
	}
	public, err := ssh.NewPublicKey(ed25519.PublicKey(key))
	if err != nil {
		return nil, fmt.Errorf("read pinned SSH host identity: %w", err)
	}
	return ssh.FixedHostKey(public), nil
}
func dialMeshSSH(ctx context.Context, host HostRecord, stateDir string, port uint16) (*ssh.Client, error) {
	_, key, err := identity.LoadPrivate(stateDir)
	if err != nil {
		return nil, fmt.Errorf("load Mesh SSH identity: %w", err)
	}
	return dialMeshSSHWithKey(ctx, host, key, port)
}

func dialMeshSSHWithKey(ctx context.Context, host HostRecord, key ed25519.PrivateKey, port uint16) (*ssh.Client, error) {
	callback, err := meshSSHHostKeyCallback(host.MeshIdentity)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return nil, fmt.Errorf("prepare SSH device signer: %w", err)
	}
	endpoint, err := url.Parse(host.Endpoint)
	if err != nil || endpoint.Hostname() == "" {
		return nil, errors.New("SSH host has an invalid endpoint")
	}
	address := net.JoinHostPort(endpoint.Hostname(), strconv.Itoa(int(port)))
	raw, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", address)
	if err != nil {
		if connectErr := classifyConnectError(host, address, err); connectErr != nil {
			return nil, connectErr
		}
		return nil, fmt.Errorf("connect SSH host %s: %w", HostLabel(host), err)
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
	conn, chans, requests, err := ssh.NewClientConn(raw, address, &ssh.ClientConfig{User: "mesh", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: callback})
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("authenticate SSH host %s: %w", HostLabel(host), err)
	}
	_ = raw.SetDeadline(time.Time{})
	return ssh.NewClient(conn, chans, requests), nil
}

const appSSHAdmissionAttempts = 10
const appSSHAdmissionDelay = 100 * time.Millisecond

var errAppSSHRateLimited = errors.New(sshd.RateLimitMessage)

func remoteAppRequest(ctx context.Context, client *ssh.Client, r appspkg.Request) (appspkg.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	stopConnection := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stopConnection()
	for attempt := range appSSHAdmissionAttempts {
		if err := ctx.Err(); err != nil {
			return appspkg.Result{}, fmt.Errorf("app SSH request canceled: %w", err)
		}
		result, err := remoteAppRequestOnce(ctx, client, r)
		if !errors.Is(err, errAppSSHRateLimited) {
			return result, err
		}
		if attempt == appSSHAdmissionAttempts-1 {
			return appspkg.Result{}, fmt.Errorf("app SSH admission refused after %d attempts: %w", appSSHAdmissionAttempts, err)
		}
		timer := time.NewTimer(appSSHAdmissionDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return appspkg.Result{}, fmt.Errorf("app SSH admission wait canceled: %w", ctx.Err())
		case <-timer.C:
		}
		timer.Stop()
	}
	return appspkg.Result{}, errAppSSHRateLimited
}

func remoteAppRequestOnce(ctx context.Context, client *ssh.Client, r appspkg.Request) (appspkg.Result, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return appspkg.Result{}, fmt.Errorf("encode app SSH request: %w", err)
	}
	session, err := client.NewSession()
	if err != nil {
		return appspkg.Result{}, appTransportError{err: fmt.Errorf("open app SSH session: %w", err)}
	}
	defer session.Close() //nolint:errcheck // RPC result decides the outcome
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer stop()
	session.Stdin = bytes.NewReader(append(data, '\n'))
	var out, stderr appLimitedBuffer
	out.limit = appspkg.ChunkSize * 2
	stderr.limit = 4096
	session.Stdout = &out
	session.Stderr = &stderr
	if err = session.Run("app"); err != nil {
		var exit *ssh.ExitError
		if errors.As(err, &exit) {
			if exit.ExitStatus() == 1 && strings.TrimSpace(stderr.String()) == sshd.RateLimitMessage {
				return appspkg.Result{}, fmt.Errorf("app SSH request: %w: %w", errAppSSHRateLimited, err)
			}
			return appspkg.Result{}, appRPCError{msg: fmt.Sprintf("app SSH request: %v: %s", err, safeRemoteText(stderr.String()))}
		}
		return appspkg.Result{}, appTransportError{err: fmt.Errorf("app SSH request: %w: %s", err, safeRemoteText(stderr.String()))}
	}
	var reply appSSHReply
	if err = json.Unmarshal(out.Bytes(), &reply); err != nil {
		return appspkg.Result{}, appTransportError{err: fmt.Errorf("decode app SSH response: %w", err)}
	}
	if reply.Error != "" {
		return appspkg.Result{}, appRPCError{msg: safeRemoteText(reply.Error)}
	}
	return reply.Result, nil
}

type appLimitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *appLimitedBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.Len() {
		return 0, errors.New("app transfer exceeds byte limit")
	}
	return b.Buffer.Write(data)
}
