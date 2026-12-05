package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	charmssh "charm.land/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"golang.org/x/sys/unix"
)

const addFixtureTailnet = `{"BackendState":"Running","Self":{"DNSName":"test.invalid.","TailscaleIPs":["100.64.0.70"]},"Peer":{}}`

func TestMeshAddSkippedUploadHonorsUpdateLock(t *testing.T) {
	mesh := buildMeshTestBinary(t)
	root := t.TempDir()
	client, remote := filepath.Join(root, "client"), filepath.Join(root, "remote")
	binary := filepath.Join(remote, ".local", "bin", "mesh")
	contents, err := os.ReadFile(mesh) //nolint:gosec // fixture binary built above
	if err != nil {
		t.Fatal(err)
	}
	addTestDirectory(t, filepath.Dir(binary))
	addTestFile(t, binary, contents, 0o700)
	lock, err := os.OpenFile(binary+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test owns this lock path
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close() //nolint:errcheck // release the fixture lock
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(contents))
	addr, trace := startAddFixtureSSH(t, remote, client, binary, sum)
	bin := filepath.Join(client, "tools")
	addTestDirectory(t, bin)
	addTestFile(t, filepath.Join(bin, "tailscale"), []byte("#!/bin/sh\nprintf '%s\\n' '"+addFixtureTailnet+"'\n"), 0o700)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, mesh, "add", "fixture@"+addr, "--yes", "--identity-file", filepath.Join(client, "adopter")) //nolint:gosec // local fixture command
	cmd.Env = []string{"HOME=" + client, "PATH=" + bin + ":/usr/bin:/bin", "MESH_STATE_DIR=" + filepath.Join(client, "state"), "MESH_CONFIG_DIR=" + filepath.Join(client, "config")}
	output, err := cmd.CombinedOutput()
	if err == nil || !bytes.Contains(output, []byte("installation or update is in progress")) {
		t.Fatalf("mesh add should reach the installer lock without uploading: %v\n%s", err, output)
	}
	select {
	case command := <-trace:
		if !strings.Contains(command, "'"+sum+"' '' ") {
			t.Fatalf("installer did not receive the skipped-upload digest and empty source: %s", command)
		}
	default:
		t.Fatal("mesh add never reached the remote installer")
	}
}

func startAddFixtureSSH(t *testing.T, remote, client, binary, digest string) (string, <-chan string) {
	t.Helper()
	host := addFixtureSSHKey(t, "")
	adopter := addFixtureSSHKey(t, filepath.Join(client, "adopter"))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	addTestDirectory(t, filepath.Join(client, ".ssh"))
	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, host.PublicKey()) + "\n"
	addTestFile(t, filepath.Join(client, ".ssh", "known_hosts"), []byte(line), 0o600)
	trace := make(chan string, 1)
	fixture := addSSHFixture{remote: remote, binary: binary, digest: digest, trace: trace}
	server := &charmssh.Server{
		Handler: fixture.handle,
		PublicKeyHandler: func(_ charmssh.Context, key charmssh.PublicKey) bool {
			return charmssh.KeysEqual(key, adopter.PublicKey())
		},
	}
	server.AddHostKey(host)
	exited := make(chan error, 1)
	go func() { exited <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-exited; err != nil && !errors.Is(err, charmssh.ErrServerClosed) {
			t.Errorf("fixture SSH server: %v", err)
		}
	})
	return addr, trace
}

type addSSHFixture struct {
	remote, binary, digest string
	trace                  chan<- string
}

func (f addSSHFixture) handle(session charmssh.Session) {
	command := session.RawCommand()
	switch {
	case command == "id -u; id -un":
		_, _ = io.WriteString(session, "1000\nfixture\n")
	case command == "uname -s; uname -m":
		osName := "Linux"
		if runtime.GOOS == "darwin" {
			osName = "Darwin"
		}
		_, _ = fmt.Fprintf(session, "%s\n%s\n", osName, runtime.GOARCH)
	case strings.Contains(command, "MESH_TAILSCALE_VARIANT"):
		_, _ = io.WriteString(session, addFixtureTailnet)
		_, _ = io.WriteString(session.Stderr(), "MESH_TAILSCALE_VARIANT=system\nMESH_TAILSCALE_CLI=/fixture/tailscale\n")
	case strings.Contains(command, "loginctl show-user"):
		_, _ = io.WriteString(session, "MESH_USER=fixture\nMESH_UID=1000\nLinger=yes\n")
	case command == "date +%s":
		_, _ = fmt.Fprintln(session, time.Now().Unix())
	case strings.Contains(command, "sha256sum --"):
		_, _ = fmt.Fprintln(session, f.digest)
	case strings.HasPrefix(command, `"$HOME/.local/bin/mesh" install-locked `):
		f.installer(session)
		return
	default:
		_, _ = fmt.Fprintf(session.Stderr(), "unexpected fixture SSH command: %s", command)
		_ = session.Exit(99)
		return
	}
	_ = session.Exit(0)
}

func (f addSSHFixture) installer(session charmssh.Session) {
	f.trace <- session.RawCommand()
	// No service manager may run, even if the assertion we are testing fails.
	run := exec.CommandContext(session.Context(), f.binary, "install-locked", f.binary, filepath.Join(f.remote, "state"), f.digest) //nolint:gosec // pinned fixture binary and arguments
	run.Env = []string{"HOME=" + f.remote, "PATH=/usr/bin:/bin"}
	run.Stdin = strings.NewReader("exit 99\n")
	run.Stdout, run.Stderr = session, session.Stderr()
	err := run.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		_ = session.Exit(exit.ExitCode())
		return
	}
	_ = session.Exit(0)
}

func addFixtureSSHKey(t *testing.T, path string) ssh.Signer {
	t.Helper()
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	if path != "" {
		key, err := ssh.MarshalPrivateKey(private, "temporary fixture")
		if err != nil {
			t.Fatal(err)
		}
		addTestDirectory(t, filepath.Dir(path))
		addTestFile(t, path, pem.EncodeToMemory(key), 0o600)
	}
	return signer
}

func addTestDirectory(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func addTestFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil { //nolint:gosec // private test-owned paths and permissions
		t.Fatal(err)
	}
}
