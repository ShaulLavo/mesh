package daemon

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/testenv"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/update/local"
)

func TestLocalUpdateRequiresOwnerSocketAndConfiguredInstallation(t *testing.T) {
	root := t.TempDir()
	updater := local.New(root, filepath.Join(root, "mesh"), release.Build{Version: "v0.1.1"}, func() bool { return false })
	request := protocol.Control{Type: protocol.TypeUpdateCheck, RequestID: "check"}
	if _, err := updateCheckResponse(t.Context(), updater, request); err == nil {
		t.Fatal("update check accepted without the owner socket")
	}
	owner := context.WithValue(t.Context(), localClientKey{}, true)
	if _, err := updateCheckResponse(owner, nil, request); err == nil {
		t.Fatal("update check accepted without a managed executable")
	}
	if _, err := updateCheckResponse(owner, updater, request); err == nil {
		t.Fatal("update check accepted without a signing key")
	}
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	restore := release.UpdateKey
	release.UpdateKey = base64.StdEncoding.EncodeToString(public)
	t.Cleanup(func() { release.UpdateKey = restore })
	updater = local.New(root, filepath.Join(root, "mesh"), release.Build{Version: "v0.1.1"}, func() bool { return false })
	if _, err := updateCheckResponse(owner, updater, request); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("owner update check accepted without a ready daemon: %v", err)
	}
	updater = local.New(root, filepath.Join(root, "mesh"), release.Build{Version: "v0.1.1"}, func() bool { return true })
	response, err := updateCheckResponse(owner, updater, request)
	if err != nil || response.Type != protocol.TypeUpdateScheduled {
		t.Fatalf("ready baseline could not schedule without opening a second Unix socket: %v", err)
	}
}

func TestWatcherHealthAnswersWhenOnlyUnixSlotIsTaken(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	socket := filepath.Join(testenv.SocketTempDir(t), "daemon.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	occupied := make(chan struct{})
	group := newConnectionGroup(func(ctx context.Context, _ transport.Conn) error {
		close(occupied)
		<-ctx.Done()
		return nil
	})
	group.limit = 1
	group.updateHealth = updateHealthSnapshot(func() bool { return true })
	done := make(chan error, 1)
	go func() { done <- serveUnixConnections(ctx, listener, group) }()
	defer func() {
		cancel()
		_ = listener.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
		group.wait()
	}()
	holder, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close() //nolint:errcheck // test-owned socket
	select {
	case <-occupied:
	case <-time.After(5 * time.Second):
		t.Fatal("Unix connection did not reserve its slot")
	}
	reader := func(kind, id string) protocol.Control {
		t.Helper()
		return readBusyUnixControl(t, socket, protocol.Control{Type: kind, RequestID: id})
	}
	if reply := reader(protocol.TypeHostInfo, "ordinary"); reply.Type != protocol.TypeError {
		t.Fatalf("ordinary request bypassed the occupied slot: %s", reply.Type)
	}
	if reply := reader(protocol.TypeUpdateCheck, protocol.UpdateHealthRequestID); reply.Type != protocol.TypeError {
		t.Fatalf("update mutation bypassed the occupied slot: %s", reply.Type)
	}
	reply := reader(protocol.TypeHostInfo, protocol.UpdateHealthRequestID)
	if reply.Host == nil || reply.Host.Ready == nil || !*reply.Host.Ready {
		t.Fatalf("one-shot health request was starved: %s", reply.Type)
	}
	if reply.Host.Build == nil || reply.Host.Build.Digest == "" || reply.Host.Build.Digest != release.Current().Digest || reply.Host.MachineName != "" || reply.Host.Update != nil {
		t.Fatal("overflow health reply must contain the running build identity and no mutable host details")
	}
}

func readBusyUnixControl(t *testing.T, socket string, request protocol.Control) protocol.Control {
	t.Helper()
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck // test-owned socket
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	data, err := request.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.NewWriter(conn).WriteControl(data); err != nil {
		t.Fatal(err)
	}
	frame, err := protocol.NewReader(conn).ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	reply, err := protocol.DecodeControl(frame.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}
