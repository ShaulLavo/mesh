package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/shaul/mesh/internal/identity"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/transfer"
	"github.com/shaul/mesh/internal/transport"
)

func TestClientServerCopyDoesNotCreateSessionAndCleansDisconnect(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "output")
	client := newServerTestConn()
	catalog := &lifecycleTestCatalog{}
	lifecycle := mustServerTestLifecycle(t, catalog, failingServerTestConnector())
	server, err := newClientServer(lifecycle, failingServerTestConnector(), noServiceControl{}, disabledCertificateController{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Handle(localServerContext(t.Context()), client) }()
	client.pushRead(copyServerFrame(t, "begin-copy", transfer.Request{Action: "upload.begin", Path: dest, Info: transfer.Info{Name: "source"}}))
	begin := decodeServerControl(t, client.nextWrite(t))
	if begin.Type != protocol.TypeCopyResult || begin.RequestID != "begin-copy" || begin.SessionID != "" {
		t.Fatalf("copy begin response = %+v", begin)
	}
	client.pushRead(copyServerFrame(t, "chunk-copy", transfer.Request{Action: "upload.chunk", Data: []byte("incomplete archive")}))
	chunk := decodeServerControl(t, client.nextWrite(t))
	if chunk.Type != protocol.TypeCopyResult || chunk.RequestID != "chunk-copy" {
		t.Fatalf("copy chunk response = %+v", chunk)
	}
	client.pushReadError(io.EOF)
	if err := waitServerResult(t, done, "copy client disconnect"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("copy left destination or staged data: %v (%v)", entries, err)
	}
	if len(catalog.sessions) != 0 {
		t.Fatalf("copy created persistent sessions: %+v", catalog.sessions)
	}
}

func TestClientServerMalformedCopyIsCorrelatedAndKeepsServing(t *testing.T) {
	client := newServerTestConn()
	lifecycle := mustServerTestLifecycle(t, &serverTestCatalog{}, failingServerTestConnector())
	server, err := newClientServer(lifecycle, failingServerTestConnector(), noServiceControl{}, disabledCertificateController{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Handle(localServerContext(t.Context()), client) }()
	client.pushRead(serverControlFrame(t, protocol.Control{Type: protocol.TypeCopyRequest, RequestID: "malformed", Copy: json.RawMessage(`[]`)}))
	assertServerError(t, client.nextWrite(t), "malformed", "", "decode copy request")
	client.pushRead(serverControlFrame(t, protocol.Control{Type: protocol.TypeHostInfo, RequestID: "after-copy"}))
	response := decodeServerControl(t, client.nextWrite(t))
	if response.Type != protocol.TypeHostInfoResult || response.RequestID != "after-copy" {
		t.Fatalf("after invalid copy response = %+v", response)
	}
	client.pushReadError(io.EOF)
	if err := waitServerResult(t, done, "copy error recovery"); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateOnlyConnectionCannotSendCopy(t *testing.T) {
	state := t.TempDir()
	host, _, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	peer, key, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := identity.TrustProfileAdministrator(t.Context(), state, peer.ID); err != nil {
		t.Fatal(err)
	}
	auth, err := controlAuthentication(state)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = transport.ServeWithOptions(w, r, transport.ServeOptions{Auth: auth}, func(_ context.Context, conn transport.Conn) error {
			_, err := conn.ReadFrame()
			if err != nil {
				return fmt.Errorf("reject copy on profile carrier: %w", err)
			}
			t.Error("profile-only carrier admitted a copy frame")
			return nil
		})
	}))
	t.Cleanup(server.Close)
	options := transport.DialOptions{Auth: &transport.Authentication{Key: key, ExpectedIdentity: host.ID, Admission: transport.ProfileAdmission}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	conn, err := transport.DialOnce(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	frame := copyServerFrame(t, "updater-copy", transfer.Request{Action: "upload.begin", Path: filepath.Join(t.TempDir(), "forbidden"), Info: transfer.Info{Name: "source"}})
	if err := conn.WriteFrame(frame); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ReadFrame(); err == nil {
		t.Fatal("updater-only connection admitted a copy request")
	}
	if ctx.Err() != nil {
		t.Fatal("copy denial did not settle before the connection deadline")
	}
}

func copyServerFrame(t *testing.T, id string, request transfer.Request) protocol.Frame {
	t.Helper()
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return serverControlFrame(t, protocol.Control{Type: protocol.TypeCopyRequest, RequestID: id, Copy: payload})
}
