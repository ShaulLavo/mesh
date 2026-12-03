package worker

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/testenv"
)

// Input that reaches the worker after its command exited must not close the
// attachment before the exit frame is written. A slow client keeps output
// queued ahead of the exit frame, which is when a reader-side close would
// discard it.
func TestWorkerDeliversExitFrameDespiteInputAfterExit(t *testing.T) {
	root := testenv.SocketTempDir(t)
	dir := filepath.Join(root, "s")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stop := filepath.Join(root, "stop")
	// The output must outgrow the socket buffers so the writer stays blocked,
	// yet stay under the worker's 256 queued frames, past which it drops a slow
	// client. macOS reads the PTY in 1 KiB chunks, so 1 MiB would be 1024 frames
	// there, where Linux reads 32 KiB chunks.
	outputBytes := 1 << 20
	if runtime.GOOS == "darwin" {
		outputBytes = 100 << 10
	}
	done := make(chan error, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		_, err := Run(Config{
			ID: "7K3D", Dir: dir, Cwd: root, Cols: 80, Rows: 24,
			Env: []string{"PATH=/usr/bin:/bin", "TERM=xterm-256color", "LANG=C"},
			Command: []string{"/bin/sh", "-c",
				fmt.Sprintf(`head -c %d /dev/zero | tr '\0' x; while [ ! -e "$1" ]; do sleep 0.01; done; exit 7`, outputBytes), "late-input", stop},
		})
		done <- err
	}()
	// On failure, release the child and join the worker before the directory
	// is removed.
	t.Cleanup(func() {
		_ = os.WriteFile(stop, nil, 0o600)
		select {
		case <-joined:
		case <-time.After(time.Minute):
			t.Error("worker did not stop after its test")
		}
	})
	socketPath := paths.Socket(dir)
	conn := dialWorkerWhenReady(t, socketPath)
	defer conn.Close() //nolint:errcheck // test connection cleanup
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	if err := protocol.NewWriter(conn).WriteControlMsg(protocol.Control{Type: protocol.TypeAttach, SessionID: "7K3D"}); err != nil {
		t.Fatal(err)
	}

	// The client reads nothing, so the writer stays blocked on queued output.
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	input := protocol.NewWriter(conn)
	sid, err := protocol.NewSessionID("7K3D")
	if err != nil {
		t.Fatal(err)
	}
	// Keep sending past the exit. A failed write only means the worker already
	// closed the connection, which the read below judges.
	for range 120 {
		time.Sleep(25 * time.Millisecond)
		if err := input.WriteInput(sid, []byte("late\n")); err != nil {
			break
		}
	}

	reader := protocol.NewReader(conn)
	for {
		frame, err := reader.ReadFrame()
		if err != nil {
			t.Fatalf("connection ended without the exit frame: %v", err)
		}
		if frame.Kind != protocol.KindControl {
			continue
		}
		message, err := protocol.DecodeControl(frame.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if message.Type != protocol.TypeExit {
			continue
		}
		if message.ExitCode == nil || *message.ExitCode != 7 {
			t.Fatalf("exit frame = %+v, want status 7", message)
		}
		break
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("worker did not stop")
	}
}

func dialWorkerWhenReady(t *testing.T, socketPath string) net.Conn {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		conn, err := net.Dial("unix", socketPath)
		if err == nil {
			return conn
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial worker socket: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A client that returns as soon as it reads the exit frame, like `mesh` does
// before a script runs `mesh logs` or removes the state directory, must find
// the outcome, scrollback and final recovery checkpoint already on disk, with
// no write still in progress.
func TestWorkerRecordsExitBeforeAnnouncingIt(t *testing.T) {
	root := testenv.SocketTempDir(t)
	dir := filepath.Join(root, "s")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stop := filepath.Join(root, "stop")
	done := make(chan error, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		_, err := Run(Config{
			ID: "7K3E", HostID: "test-host", Dir: dir, Cwd: root, Cols: 80, Rows: 24,
			Env:     []string{"PATH=/usr/bin:/bin", "TERM=xterm-256color", "LANG=C"},
			Command: []string{"/bin/sh", "-c", `while [ ! -e "$1" ]; do sleep 0.01; done; printf 'recorded-before-exit\n'; exit 5`, "record-exit", stop},
		})
		done <- err
	}()
	// On failure, release the child and join the worker before the directory
	// is removed.
	t.Cleanup(func() {
		_ = os.WriteFile(stop, nil, 0o600)
		select {
		case <-joined:
		case <-time.After(time.Minute):
			t.Error("worker did not stop after its test")
		}
	})
	conn := dialWorkerWhenReady(t, paths.Socket(dir))
	defer conn.Close() //nolint:errcheck // test connection cleanup
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	if err := protocol.NewWriter(conn).WriteControlMsg(protocol.Control{Type: protocol.TypeAttach, SessionID: "7K3E"}); err != nil {
		t.Fatal(err)
	}
	reader := protocol.NewReader(conn)
	readUntilControl(t, reader, protocol.TypeAttached)
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	readUntilExit(t, reader, 5)

	meta, err := ReadMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	if meta.State != StateExited || meta.ExitCode == nil || *meta.ExitCode != 5 {
		t.Fatalf("meta after exit frame = state %q, code %v; want exited with 5", meta.State, meta.ExitCode)
	}
	logged, err := os.ReadFile(paths.Log(dir))
	if err != nil || !strings.Contains(string(logged), "recorded-before-exit") {
		t.Fatalf("scrollback after exit frame = %q, %v", logged, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Contains(names, "recovery.json") || slices.ContainsFunc(names, func(name string) bool { return strings.Contains(name, ".tmp") }) {
		t.Fatalf("session directory after exit frame = %v, want the final recovery checkpoint and no temporary file", names)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("worker did not stop")
	}
}

// readUntilControl reads frames until a control message of the given type.
func readUntilControl(t *testing.T, reader *protocol.Reader, want string) protocol.Control {
	t.Helper()
	for {
		frame, err := reader.ReadFrame()
		if err != nil {
			t.Fatalf("connection ended before %s: %v", want, err)
		}
		if frame.Kind != protocol.KindControl {
			continue
		}
		message, err := protocol.DecodeControl(frame.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if message.Type == want {
			return message
		}
	}
}

func readUntilExit(t *testing.T, reader *protocol.Reader, code int) {
	t.Helper()
	message := readUntilControl(t, reader, protocol.TypeExit)
	if message.ExitCode == nil || *message.ExitCode != code {
		t.Fatalf("exit frame = %+v, want status %d", message, code)
	}
}
