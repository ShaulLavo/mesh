package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shaul/mesh/internal/identity"
)

func TestBootstrapUnprovenOwnerCannotSaveClaim(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing pin", true: "foreign owner"}[foreign], func(t *testing.T) {
			f := namedDestination(t)
			f.host.MachineName, f.host.NameRevision = "forged", 99
			pin := ""
			if foreign {
				owner, _, err := identity.LoadOrCreate(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				pin = owner.ID
			}
			_, _, err := executeCommand(t, Dependencies{Bootstrap: func(context.Context, AddRequest) (BootstrapResult, error) {
				return BootstrapResult{Host: f.host, AuthenticatedIdentity: pin}, nil
			}}, "add", "fixture.test")
			if err == nil {
				t.Fatal("unproven bootstrap result saved a foreign claim")
			}
			config, loadErr := loadHostConfig()
			if loadErr != nil || len(config.Hosts) != 0 {
				t.Fatalf("refused bootstrap saved host: %+v %v", config, loadErr)
			}
			path, _ := ConfigPath()
			if _, err := os.Stat(filepath.Join(filepath.Dir(path), "machine-names", f.host.ID+".json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused bootstrap cached foreign claim: %v", err)
			}
		})
	}
}

func TestAppNameVerificationPrecedesSSH(t *testing.T) {
	for _, mode := range []string{"fresh", "renamed", "conflict", "exact ID after rename"} {
		t.Run(mode, func(t *testing.T) {
			f := namedDestination(t)
			f.host.MachineName, f.host.NameRevision = "destination", 1
			if err := saveNamedTestHost(t, f.host); err != nil {
				t.Fatal(err)
			}
			if mode == "renamed" || mode == "exact ID after rename" {
				if _, _, err := f.names.Rename(t.Context(), f.host.ID, "renamed", 1); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "conflict" {
				other := namedDestinationPeer(t)
				other.host.MachineName, other.host.NameRevision = "destination", 1
				if err := saveNamedTestHost(t, other.host); err != nil {
					t.Fatal(err)
				}
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			var attempts atomic.Int32
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := listener.Accept()
				if err == nil {
					attempts.Add(1)
					_ = conn.Close()
				}
			}()
			a := application{dependencies: Dependencies{DialControl: dialControlHost}}
			target := "destination"
			if mode == "exact ID after rename" {
				target = f.host.ID
			}
			port := listener.Addr().(*net.TCPAddr).Port
			if port < 1 || port > 65535 {
				t.Fatalf("invalid assigned fixture port %d", port)
			}
			opened, err := a.openApps(t.Context(), target, uint16(port)) //nolint:gosec // net.Listen assigns a valid TCP port; its bounds are checked above
			if err == nil {
				_ = opened.close()
				t.Fatal("fixture SSH unexpectedly succeeded")
			}
			_ = listener.Close()
			<-done
			if mode == "fresh" || mode == "exact ID after rename" {
				if attempts.Load() != 1 {
					t.Fatalf("fresh name never reached SSH: %v", err)
				}
				return
			}
			if attempts.Load() != 0 {
				t.Fatalf("%s name reached SSH before refusal: %v", mode, err)
			}
		})
	}
}

func TestHostConfigUnknownFieldsAreRefused(t *testing.T) {
	for _, field := range []string{"alias", "unknown", "root", "dashboard"} {
		t.Run(field, func(t *testing.T) {
			f := namedDestination(t)
			data, _ := json.Marshal(f.host)
			var host map[string]any
			_ = json.Unmarshal(data, &host)
			config := map[string]any{"version": 1, "hosts": []any{host}}
			switch field {
			case "root":
				config["unknown"] = "typo"
			case "dashboard":
				config["dashboard"] = map[string]any{"unknown": "typo"}
			default:
				host[field] = "typo"
			}
			data, _ = json.Marshal(config)
			path, _ := ConfigPath()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadHosts(); err == nil {
				t.Fatalf("unknown %s accepted", field)
			}
		})
	}
}

func TestDuplicateOwnerInputsRefuseBeforeProjection(t *testing.T) {
	host := HostRecord{ID: "same-owner", MachineName: "garden", NameRevision: 1}
	if _, _, err := resolveDeclaredArgument("garden", []HostRecord{host, host}); err == nil || !strings.Contains(err.Error(), "duplicate host ID") {
		t.Fatalf("duplicate identity entered conflict suffix loop: %v", err)
	}
}
