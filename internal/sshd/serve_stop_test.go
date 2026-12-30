package sshd

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

const serveHelperVariable = "MESH_SSHD_SERVE_HELPER"

type serveHelperConfig struct {
	Seed           []byte
	AuthorizedKeys string
	Addr           string
}

// TestServeHelper is a daemon reduced to its SSH server: SIGTERM stops it and
// it exits as soon as Serve returns.
func TestServeHelper(_ *testing.T) {
	raw := os.Getenv(serveHelperVariable)
	if raw == "" {
		return
	}
	var config serveHelperConfig
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	err := Serve(ctx, Config{HostKey: ed25519.NewKeyFromSeed(config.Seed), AuthorizedKeys: config.AuthorizedKeys,
		Addr: config.Addr, ScopeMembership: fixtureNoScopes,
		Handler: func(context.Context, Session) (int, error) { return 0, nil }})
	if err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

// Nothing ends a command after its daemon has exited: the service managers
// leave the daemon's children alone.
func TestStoppedServerLeavesNoCommandBehind(t *testing.T) {
	for name, pty := range map[string]bool{"pipes": false, "terminal": true} {
		t.Run(name, func(t *testing.T) { assertStopEndsCommand(t, pty) })
	}
}

func assertStopEndsCommand(t *testing.T, pty bool) {
	t.Helper()
	server, client := startServeHelper(t)
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if pty {
		if err := session.RequestPty("xterm", 24, 80, nil); err != nil {
			t.Fatal(err)
		}
	}
	pid := startBackgroundSleep(t, session, `trap '' HUP; echo $$; exec sleep 300`)
	if err := server.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := server.Wait(); err != nil {
		t.Fatalf("server stop: %v", err)
	}
	awaitRetainedExit(t, pid)
}

func startServeHelper(t *testing.T) (*exec.Cmd, *gossh.Client) {
	t.Helper()
	private, host := generatePrivateKey(t), generatePrivateKey(t)
	config := serveHelperConfig{Seed: host.Seed(), AuthorizedKeys: writeAuthorizedKeys(t, private, 0o600), Addr: reserveEndpoint(t, "127.0.0.1")}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	server := exec.Command(os.Args[0], "-test.run=^TestServeHelper$") //nolint:gosec // test helper in the current executable
	server.Env = append(os.Environ(), serveHelperVariable+"="+string(raw))
	server.Stdout, server.Stderr = io.Discard, io.Discard
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if server.ProcessState == nil {
			_ = server.Process.Kill()
			_ = server.Wait()
		}
	})
	conn := waitForListener(t, config.Addr)
	expected, err := gossh.NewPublicKey(host.Public())
	if err != nil {
		t.Fatal(err)
	}
	transport, channels, requests, err := gossh.NewClientConn(conn, config.Addr, clientConfig(t, private, gossh.FixedHostKey(expected)))
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	client := gossh.NewClient(transport, channels, requests)
	t.Cleanup(func() { _ = client.Close() })
	return server, client
}
