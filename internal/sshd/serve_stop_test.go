package sshd

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"testing/synctest"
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
	ctx, _ := signal.NotifyContext(context.Background(), syscall.SIGTERM) //nolint:govet // the process exits with Serve
	err := Serve(ctx, Config{HostKey: ed25519.NewKeyFromSeed(config.Seed), AuthorizedKeys: config.AuthorizedKeys,
		Addr: config.Addr, ScopeMembership: fixtureNoScopes, Ready: func() { fmt.Println("ready") },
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
	// The race detector sleeps for a second at exit, long enough for a handler
	// that nobody waited for to finish its work.
	server.Env = append(os.Environ(), serveHelperVariable+"="+string(raw), "GORACE=atexit_sleep_ms=0")
	output, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if server.ProcessState == nil {
			_ = server.Process.Kill()
			_ = server.Wait()
		}
	})
	if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("server start: %q, %v", line, err)
	}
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

func TestCommandGroupStopIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		group := &commandGroup{}
		if !group.begin() {
			t.Fatal("a running server refused a command")
		}
		started := time.Now()
		if group.stop(time.Second) || time.Since(started) != time.Second {
			t.Fatalf("stop with a running command took %s", time.Since(started))
		}
		if group.begin() {
			t.Fatal("a stopped server started a command")
		}
		group.done()
		if !group.stop(time.Second) {
			t.Fatal("stop did not see that every command ended")
		}
	})
}
