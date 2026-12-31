package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/testenv"
	"github.com/shaul/mesh/internal/transport"
)

func TestCreateViaDaemonRoundTrip(t *testing.T) {
	wantCommand := []string{"sh", "-c", "printf ready"}
	socketPath, serverDone := startDaemonCreateServer(t, func(conn transport.Conn, request protocol.Control) error {
		if request.Type != protocol.TypeCreate {
			return fmt.Errorf("request type = %q, want %q", request.Type, protocol.TypeCreate)
		}
		requestID, err := hex.DecodeString(request.RequestID)
		if err != nil || len(requestID) != 16 {
			return fmt.Errorf("request ID = %q, want 16 random bytes encoded as hex", request.RequestID)
		}
		if !slices.Equal(request.Command, wantCommand) {
			return fmt.Errorf("command = %q, want %q", request.Command, wantCommand)
		}
		if request.Cwd != "/tmp/project" || request.Cols != 132 || request.Rows != 43 {
			return fmt.Errorf("create options = cwd %q, %dx%d", request.Cwd, request.Cols, request.Rows)
		}
		return writeDaemonControl(conn, protocol.Control{
			Type:      protocol.TypeCreated,
			RequestID: request.RequestID,
			SessionID: "7K3D",
		})
	})

	got, err := CreateViaDaemon(context.Background(), DaemonCreateOptions{
		SocketPath: socketPath,
		Command:    wantCommand,
		Cwd:        "/tmp/project",
		Cols:       132,
		Rows:       43,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != "7K3D" {
		t.Fatalf("session ID = %q, want 7K3D", got)
	}
	awaitDaemonServer(t, serverDone)
}

func TestListViaDaemonRoundTrip(t *testing.T) {
	createdAt := time.Date(2026, time.August, 29, 20, 0, 0, 0, time.UTC)
	want := []protocol.SessionInfo{{
		ID:        "7K3D",
		HostID:    "khI9qfAZ1eqQXe4C2JhMIfS8lwSL_GC5Aef-MsKEYZE",
		Command:   []string{"sh", "-c", "printf ready"},
		Cwd:       "/tmp/project",
		State:     "running",
		CreatedAt: createdAt,
	}}
	socketPath, serverDone := startDaemonCreateServer(t, func(conn transport.Conn, request protocol.Control) error {
		if request.Type != protocol.TypeList {
			return fmt.Errorf("request type = %q, want %q", request.Type, protocol.TypeList)
		}
		return writeDaemonControl(conn, protocol.Control{
			Type:      protocol.TypeListed,
			RequestID: request.RequestID,
			Sessions:  want,
		})
	})

	got, err := ListViaDaemon(context.Background(), socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(got, want, func(a, b protocol.SessionInfo) bool {
		return a.ID == b.ID && a.HostID == b.HostID && slices.Equal(a.Command, b.Command) && a.Cwd == b.Cwd && a.State == b.State && a.CreatedAt.Equal(b.CreatedAt)
	}) {
		t.Fatalf("sessions = %#v, want %#v", got, want)
	}
	awaitDaemonServer(t, serverDone)
}

func TestListViaDaemonRejectsInvalidCatalogEntry(t *testing.T) {
	socketPath, serverDone := startDaemonCreateServer(t, func(conn transport.Conn, request protocol.Control) error {
		return writeDaemonControl(conn, protocol.Control{
			Type:      protocol.TypeListed,
			RequestID: request.RequestID,
			Sessions: []protocol.SessionInfo{{
				ID:        "7k3d",
				HostID:    "khI9qfAZ1eqQXe4C2JhMIfS8lwSL_GC5Aef-MsKEYZE",
				Command:   []string{"sh"},
				State:     "running",
				CreatedAt: time.Now(),
			}},
		})
	})

	if _, err := ListViaDaemon(context.Background(), socketPath); err == nil {
		t.Fatal("invalid catalog entry was accepted")
	}
	awaitDaemonServer(t, serverDone)
}

func TestCreateViaDaemonRejectsInvalidOptionsBeforeDial(t *testing.T) {
	missingSocket := filepath.Join(compactSocketTempDir(t), "missing.sock")
	tests := []struct {
		name string
		ctx  context.Context
		opts DaemonCreateOptions
	}{
		{name: "nil context", opts: DaemonCreateOptions{SocketPath: missingSocket, Command: []string{"sh"}}},
		{name: "empty socket", ctx: context.Background(), opts: DaemonCreateOptions{Command: []string{"sh"}}},
		{name: "blank socket", ctx: context.Background(), opts: DaemonCreateOptions{SocketPath: " \t", Command: []string{"sh"}}},
		{name: "missing command", ctx: context.Background(), opts: DaemonCreateOptions{SocketPath: missingSocket}},
		{name: "empty executable", ctx: context.Background(), opts: DaemonCreateOptions{SocketPath: missingSocket, Command: []string{"", "arg"}}},
		{name: "negative columns", ctx: context.Background(), opts: DaemonCreateOptions{SocketPath: missingSocket, Command: []string{"sh"}, Cols: -1}},
		{name: "negative rows", ctx: context.Background(), opts: DaemonCreateOptions{SocketPath: missingSocket, Command: []string{"sh"}, Rows: -1}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := CreateViaDaemon(test.ctx, test.opts)
			if err == nil {
				t.Fatal("invalid options were accepted")
			}
			if errors.Is(err, ErrDaemonUnavailable) {
				t.Fatalf("validation reached the daemon dial: %v", err)
			}
		})
	}
}

func TestCreateViaDaemonMapsUnavailableDialFailures(t *testing.T) {
	t.Run("missing socket", func(t *testing.T) {
		_, err := CreateViaDaemon(context.Background(), DaemonCreateOptions{
			SocketPath: filepath.Join(compactSocketTempDir(t), "missing.sock"),
			Command:    []string{"sh"},
		})
		if !errors.Is(err, ErrDaemonUnavailable) {
			t.Fatalf("error = %v, want ErrDaemonUnavailable", err)
		}
	})

	t.Run("refused socket", func(t *testing.T) {
		socketPath := filepath.Join(compactSocketTempDir(t), "stale.sock")
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		listener.SetUnlinkOnClose(false)
		if err := listener.Close(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(socketPath) })

		_, err = CreateViaDaemon(context.Background(), DaemonCreateOptions{
			SocketPath: socketPath,
			Command:    []string{"sh"},
		})
		if !errors.Is(err, ErrDaemonUnavailable) {
			t.Fatalf("error = %v, want ErrDaemonUnavailable", err)
		}
	})
}

func TestCreateViaDaemonPreservesOtherDialFailures(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := CreateViaDaemon(cancelled, DaemonCreateOptions{
		SocketPath: filepath.Join(compactSocketTempDir(t), "missing.sock"),
		Command:    []string{"sh"},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrDaemonUnavailable) {
		t.Fatalf("cancelled dial was mapped to ErrDaemonUnavailable: %v", err)
	}

	tooLong := filepath.Join(t.TempDir(), strings.Repeat("x", 256))
	_, err = CreateViaDaemon(context.Background(), DaemonCreateOptions{
		SocketPath: tooLong,
		Command:    []string{"sh"},
	})
	if err == nil {
		t.Fatal("overlong Unix socket path was accepted")
	}
	if errors.Is(err, ErrDaemonUnavailable) {
		t.Fatalf("non-ENOENT/non-ECONNREFUSED dial failure was mapped to ErrDaemonUnavailable: %v", err)
	}
}

func TestCreateViaDaemonReturnsDaemonError(t *testing.T) {
	socketPath, serverDone := startDaemonCreateServer(t, func(conn transport.Conn, request protocol.Control) error {
		return writeDaemonControl(conn, protocol.Control{
			Type:      protocol.TypeError,
			RequestID: request.RequestID,
			Message:   "worker could not start",
		})
	})

	_, err := CreateViaDaemon(context.Background(), DaemonCreateOptions{
		SocketPath: socketPath,
		Command:    []string{"false"},
	})
	if err == nil || !strings.Contains(err.Error(), "worker could not start") {
		t.Fatalf("error = %v, want daemon message", err)
	}
	if errors.Is(err, ErrDaemonUnavailable) {
		t.Fatalf("daemon response was mapped to ErrDaemonUnavailable: %v", err)
	}
	awaitDaemonServer(t, serverDone)
}

func TestCreateViaDaemonRejectsInvalidResponses(t *testing.T) {
	tests := []struct {
		name  string
		frame func(protocol.Control) protocol.Frame
	}{
		{
			name: "non-control frame",
			frame: func(protocol.Control) protocol.Frame {
				return protocol.Frame{Kind: protocol.KindData, Payload: []byte("not a response")}
			},
		},
		{
			name: "malformed control",
			frame: func(protocol.Control) protocol.Frame {
				return protocol.Frame{Kind: protocol.KindControl, Payload: []byte("{")}
			},
		},
		{
			name: "mismatched request ID",
			frame: daemonControlFrame(func(request protocol.Control) protocol.Control {
				return protocol.Control{Type: protocol.TypeCreated, RequestID: request.RequestID + "-other", SessionID: "7K3D"}
			}),
		},
		{
			name: "unexpected response type",
			frame: daemonControlFrame(func(request protocol.Control) protocol.Control {
				return protocol.Control{Type: protocol.TypeOK, RequestID: request.RequestID}
			}),
		},
		{
			name: "non-canonical session ID",
			frame: daemonControlFrame(func(request protocol.Control) protocol.Control {
				return protocol.Control{Type: protocol.TypeCreated, RequestID: request.RequestID, SessionID: "7k3d"}
			}),
		},
		{
			name: "invalid session ID",
			frame: daemonControlFrame(func(request protocol.Control) protocol.Control {
				return protocol.Control{Type: protocol.TypeCreated, RequestID: request.RequestID, SessionID: "IIII"}
			}),
		},
		{
			name: "mismatched error request ID",
			frame: daemonControlFrame(func(request protocol.Control) protocol.Control {
				return protocol.Control{Type: protocol.TypeError, RequestID: request.RequestID + "-other", Message: "failure"}
			}),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			socketPath, serverDone := startDaemonCreateServer(t, func(conn transport.Conn, request protocol.Control) error {
				return conn.WriteFrame(test.frame(request))
			})
			_, err := CreateViaDaemon(context.Background(), DaemonCreateOptions{
				SocketPath: socketPath,
				Command:    []string{"sh"},
			})
			if err == nil {
				t.Fatal("invalid daemon response was accepted")
			}
			if errors.Is(err, ErrDaemonUnavailable) {
				t.Fatalf("protocol failure was mapped to ErrDaemonUnavailable: %v", err)
			}
			awaitDaemonServer(t, serverDone)
		})
	}
}

func TestControlRequestDoesNotEchoOversizedMismatchedRequestID(t *testing.T) {
	socketPath, serverDone := startDaemonCreateServer(t, func(conn transport.Conn, request protocol.Control) error {
		return writeDaemonControl(conn, protocol.Control{
			Type: protocol.TypeCreated, RequestID: strings.Repeat("ATTACKER\r\n", 50_000), SessionID: "7K3D",
		})
	})
	_, err := CreateViaDaemon(context.Background(), DaemonCreateOptions{SocketPath: socketPath, Command: []string{"sh"}})
	if err == nil || strings.Contains(err.Error(), "ATTACKER") || len(err.Error()) > 1024 {
		t.Fatalf("mismatched request ID error = %q (%d bytes)", err, len(err.Error()))
	}
	awaitDaemonServer(t, serverDone)
}

func TestDaemonResponseErrorIsBoundedAndCannotInjectTerminalControls(t *testing.T) {
	err := daemonResponseError("session list", "ATTACKER\r\n\u202e"+strings.Repeat("x", 10_000), "")
	if strings.ContainsAny(err.Error(), "\r\n\x1b") || strings.ContainsRune(err.Error(), '\u202e') || len(err.Error()) > maximumRemoteErrorBytes+100 {
		t.Fatalf("unsafe daemon error = %q (%d bytes)", err, len(err.Error()))
	}
}

func TestCreateViaDaemonCancellationUnblocksRead(t *testing.T) {
	requestRead := make(chan struct{})
	socketPath, serverDone := startDaemonCreateServer(t, func(conn transport.Conn, _ protocol.Control) error {
		close(requestRead)
		if _, err := conn.ReadFrame(); err == nil {
			return errors.New("client connection remained open after cancellation")
		}
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	clientDone := make(chan error, 1)
	go func() {
		_, err := CreateViaDaemon(ctx, DaemonCreateOptions{
			SocketPath: socketPath,
			Command:    []string{"sh"},
		})
		clientDone <- err
	}()

	select {
	case <-requestRead:
	case <-time.After(testenv.HangTimeout):
		t.Fatal("daemon did not receive create request")
	}
	cancel()
	select {
	case err := <-clientDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(testenv.HangTimeout):
		t.Fatal("CreateViaDaemon remained blocked after cancellation")
	}
	awaitDaemonServer(t, serverDone)
}

func startDaemonCreateServer(t *testing.T, handle func(transport.Conn, protocol.Control) error) (string, <-chan error) {
	t.Helper()
	return startDaemonControlServer(t, 1, handle)
}

func startDaemonControlServer(t *testing.T, requests int, handle func(transport.Conn, protocol.Control) error) (string, <-chan error) {
	t.Helper()
	socketPath := filepath.Join(compactSocketTempDir(t), "daemon.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	done := make(chan error, 1)
	go func() {
		for range requests {
			stream, err := listener.Accept()
			if err != nil {
				done <- err
				return
			}
			err = handleDaemonTestStream(stream, handle)
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	return socketPath, done
}

func handleDaemonTestStream(stream net.Conn, handle func(transport.Conn, protocol.Control) error) (resultErr error) {
	conn, err := transport.NewStreamConn(stream)
	if err != nil {
		_ = stream.Close()
		return fmt.Errorf("open fixture control stream: %w", err)
	}
	defer conn.Close() //nolint:errcheck // test connection cleanup
	defer func() {
		if err := closeFixtureStream(stream); err != nil && resultErr == nil {
			resultErr = err
		}
	}()
	frame, err := conn.ReadFrame()
	if err != nil {
		return fmt.Errorf("read fixture control: %w", err)
	}
	if frame.Kind != protocol.KindControl {
		return fmt.Errorf("request frame kind = %d, want control", frame.Kind)
	}
	request, err := protocol.DecodeControl(frame.Payload)
	if err != nil {
		return fmt.Errorf("decode fixture control: %w", err)
	}
	return handle(conn, request)
}

func awaitDaemonServer(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(testenv.HangTimeout):
		t.Fatal("daemon test server did not finish")
	}
}

// closeFixtureStream ends a fixture stream the way a daemon that finished its
// reply does: half-close, then read what the client still sends until it
// hangs up. Closing a Unix socket with unread client frames (a resize sent
// right after the attach reply) makes the client read ECONNRESET instead of
// EOF, which would turn an ordinary close into a client error.
func closeFixtureStream(stream net.Conn) error {
	unix, ok := stream.(*net.UnixConn)
	if !ok {
		return nil
	}
	_ = unix.CloseWrite()
	// Generous hang cap for a client that never hangs up; it is not a speed limit.
	_ = unix.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.Copy(io.Discard, unix); errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Errorf("fixture client did not hang up after the fixture closed its stream: %w", err)
	}
	return nil
}

func writeDaemonControl(conn transport.Conn, control protocol.Control) error {
	payload, err := control.Encode()
	if err != nil {
		return err
	}
	return conn.WriteFrame(protocol.Frame{Kind: protocol.KindControl, Payload: payload})
}

func daemonControlFrame(build func(protocol.Control) protocol.Control) func(protocol.Control) protocol.Frame {
	return func(request protocol.Control) protocol.Frame {
		payload, err := build(request).Encode()
		if err != nil {
			panic(err)
		}
		return protocol.Frame{Kind: protocol.KindControl, Payload: payload}
	}
}
