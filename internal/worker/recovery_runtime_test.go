package worker

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/testenv"
)

func recoveryListenerFixture(t *testing.T, reply func(net.Conn)) RecoveryRuntime {
	t.Helper()
	root := testenv.SocketTempDir(t)
	dir := filepath.Join(root, "7K3D")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteMeta(dir, Meta{ID: "7K3D", State: StateRunning, BootID: BootID(), Cwd: root, Command: []string{"/bin/sh"}}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", paths.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close() //nolint:errcheck // one bounded test response
		reply(connection)
	}()
	return RecoveryRuntime{SessionsDir: root, HostID: "test-host"}
}

func TestRecoveryLivenessRequiresAWorkerResponse(t *testing.T) {
	accepted := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	runtime := recoveryListenerFixture(t, func(conn net.Conn) {
		close(accepted)
		_, _ = protocol.NewReader(conn).ReadFrame()
		<-release
	})
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, err := recovery.Recover(ctx, recovery.Config{SessionsDir: runtime.SessionsDir, HostID: runtime.HostID,
		Runtime: runtime, BootID: BootID()}, recovery.Request{SessionID: "7K3D"})
	if err == nil {
		t.Fatal("a socket that never answered was treated as a living worker")
	}
	<-accepted
	entries, err := os.ReadDir(runtime.SessionsDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("inconclusive listener created a replacement: %v %v", entries, err)
	}
}

func TestRecoveryLivenessClosedConnectionMeansInterrupted(t *testing.T) {
	runtime := recoveryListenerFixture(t, func(conn net.Conn) {
		_, _ = protocol.NewReader(conn).ReadFrame()
	})
	source, err := runtime.Inspect(context.Background(), "7K3D")
	if err != nil || source.State != StateInterrupted {
		t.Fatalf("closed worker connection = %+v %v", source, err)
	}
}

// The boot a record names can be wrong while its worker runs, whether the
// worker answers or not. A recovery must not start a second copy beside it.
func TestRecoveryStartsNoCopyBesideAWorkerOfAnotherBoot(t *testing.T) {
	for name, answer := range map[string]func(net.Conn){
		"answering": func(conn net.Conn) {
			_, _ = protocol.NewReader(conn).ReadFrame()
			_ = protocol.NewWriter(conn).WriteControlMsg(protocol.Control{Type: protocol.TypeContained, SessionID: "7K3D",
				ContainingSessions: []protocol.SessionIdentity{{HostID: "test-host", SessionID: "7K3D"}}})
		},
		"silent": func(net.Conn) {},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := recoveryListenerFixture(t, answer)
			// A replacement would run this, so none can start.
			runtime.Executable = filepath.Join(t.TempDir(), "no-mesh")
			dir := filepath.Join(runtime.SessionsDir, "7K3D")
			nameOtherBoot(t, dir)
			startArguments(t, dir, "sleep 600 &\necho\nwait\n")
			result, err := recovery.Recover(t.Context(), recovery.Config{SessionsDir: runtime.SessionsDir, HostID: runtime.HostID,
				Runtime: runtime, BootID: BootID()}, recovery.Request{SessionID: "7K3D"})
			if name == "answering" && (err != nil || !result.Existing || result.SessionID != "7K3D") {
				t.Fatalf("recovery of an answering session = %+v %v, want the session itself", result, err)
			}
			if name == "silent" && (err == nil || !strings.Contains(err.Error(), "may still run")) {
				t.Fatalf("recovery beside a silent worker = %+v %v, want a refusal", result, err)
			}
			entries, err := os.ReadDir(runtime.SessionsDir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("recovery made a second session: %v %v", entries, err)
			}
		})
	}
}

func TestRecoveryAfterARebootFindsTheSessionInterrupted(t *testing.T) {
	runtime := recoveryListenerFixture(t, func(net.Conn) {})
	nameOtherBoot(t, filepath.Join(runtime.SessionsDir, "7K3D"))
	source, err := runtime.Inspect(t.Context(), "7K3D")
	if err != nil || source.State != StateInterrupted {
		t.Fatalf("session of an earlier boot = %+v %v, want interrupted", source, err)
	}
}

func nameOtherBoot(t *testing.T, dir string) {
	t.Helper()
	meta, err := ReadMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.BootID = "an-earlier-boot"
	if err := WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryLivenessAcceptsExactAndLegacyReplies(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "exact", true: "legacy"}[legacy], func(t *testing.T) { testAnsweredRecoveryWorker(t, legacy) })
	}
}

func testAnsweredRecoveryWorker(t *testing.T, legacy bool) {
	t.Helper()
	runtime := recoveryListenerFixture(t, func(conn net.Conn) {
		_, _ = protocol.NewReader(conn).ReadFrame()
		response := protocol.Control{Type: protocol.TypeContained, SessionID: "7K3D",
			ContainingSessions: []protocol.SessionIdentity{{HostID: "test-host", SessionID: "7K3D"}}}
		if legacy {
			response = protocol.Control{Type: protocol.TypeError, SessionID: "7K3D", Message: "expected session.attach"}
		}
		_ = protocol.NewWriter(conn).WriteControlMsg(response)
	})
	source, err := runtime.Inspect(context.Background(), "7K3D")
	if err != nil || source.State != StateRunning {
		t.Fatalf("answering worker = %+v %v", source, err)
	}
}

func TestRecoveryLivenessWrongHostAndMalformedRepliesStayInconclusive(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		t.Run(map[bool]string{false: "wrong-host", true: "malformed"}[malformed], func(t *testing.T) { testInvalidRecoveryReply(t, malformed) })
	}
}

func testInvalidRecoveryReply(t *testing.T, malformed bool) {
	t.Helper()
	runtime := recoveryListenerFixture(t, func(conn net.Conn) {
		_, _ = protocol.NewReader(conn).ReadFrame()
		if malformed {
			_ = protocol.NewWriter(conn).WriteControl([]byte("not json"))
			return
		}
		_ = protocol.NewWriter(conn).WriteControlMsg(protocol.Control{Type: protocol.TypeContained, SessionID: "7K3D",
			ContainingSessions: []protocol.SessionIdentity{{HostID: "another-host", SessionID: "7K3D"}}})
	})
	if source, err := runtime.Inspect(context.Background(), "7K3D"); err == nil {
		t.Fatalf("invalid worker response declared liveness or interruption: %+v", source)
	}
}

func TestRecoveryInspectionTellsAnUnusedReservationFromAStartedOne(t *testing.T) {
	runtime := RecoveryRuntime{SessionsDir: filepath.Join(t.TempDir(), "s"), HostID: "test-host"}
	ref, err := runtime.Reserve(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	unused, err := runtime.InspectNow(t.Context(), ref.ID)
	if err != nil || unused.Published || !unused.Unlaunched || unused.Reservation == nil || *unused.Reservation != ref {
		t.Fatalf("unused reservation = %+v %v", unused, err)
	}
	// A launch opens the worker's log before it starts anything.
	if err := os.WriteFile(paths.Log(filepath.Join(runtime.SessionsDir, ref.ID)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if started, err := runtime.InspectNow(t.Context(), ref.ID); err != nil || started.Published || started.Unlaunched {
		t.Fatalf("started reservation = %+v %v", started, err)
	}
}
