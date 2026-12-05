package daemon

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/update/local"
)

func TestLocalUpdateRequiresOwnerSocketAndConfiguredInstallation(t *testing.T) {
	root := t.TempDir()
	updater := local.New(root, filepath.Join(root, "mesh"), release.Build{Version: "v0.1.1"})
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
	updater = local.New(root, filepath.Join(root, "mesh"), release.Build{Version: "v0.1.1"})
	if _, err := updateCheckResponse(owner, updater, request); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("owner update check accepted without a ready daemon: %v", err)
	}
}
