package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/transport"
)

// addMac runs mesh add for a Mac whose launchctl exits with status. It returns
// the commands sent to the Mac and whether mesh add reached the first step that
// changes something. That step always fails.
func addMac(t *testing.T, status string) (commands []string, provisioned bool, err error) {
	t.Helper()
	tools := t.TempDir()
	for name, body := range map[string]string{
		"launchctl": "exit " + status,
		"id":        "case \"$1\" in -u) echo 501 ;; -un) echo fixture ;; esac",
	} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // executable fixture in an isolated directory
			t.Fatal(err)
		}
	}
	remote := &stubRemote{run: func(command string, stdin io.Reader) ([]byte, []byte, error) {
		commands = append(commands, command)
		if command == "uname -s; uname -m" {
			return []byte("Darwin\narm64\n"), nil, nil
		}
		run := exec.CommandContext(t.Context(), "/bin/sh", "-c", command) //nolint:gosec // the login check against fixture tools
		run.Env = []string{"PATH=" + tools, "HOME=" + tools}
		run.Stdin = stdin
		var stdout, stderr bytes.Buffer
		run.Stdout, run.Stderr = &stdout, &stderr
		err := run.Run()
		return stdout.Bytes(), stderr.Bytes(), err
	}}
	_, err = run(t.Context(), Options{Target: "alice@bootstrap-fixture.invalid", StateDir: t.TempDir()}, dependencies{
		localTailnet: func(context.Context) error { return nil },
		servingPeer:  noServingPeer,
		sshConfig:    noSSHConfig,
		connect:      func(context.Context, target, SSHOptions) (remoteHost, error) { return remote, nil },
		discover: func(context.Context, remoteHost) (tailscaleObservation, error) {
			return tailscaleObservation{State: tailscaleMissing}, nil
		},
		provision: func(context.Context, remoteHost, provisionRequest) (provisionResult, error) {
			provisioned = true
			return provisionResult{}, errors.New("fixture provision failure")
		},
		resolveBinary: func(context.Context, binarySelection, Platform) (resolvedBinary, error) {
			t.Error("mesh add prepared the transfer")
			return resolvedBinary{}, errors.New("unexpected transfer")
		},
		install: func(context.Context, remoteHost, installRequest) (bool, error) {
			t.Error("mesh add ran the installer")
			return false, errors.New("unexpected installation")
		},
		verify: func(context.Context, []string, uint16, string, *transport.Authentication) (verifiedHost, string, error) {
			return verifiedHost{}, "", errors.New("unexpected verification")
		},
		checkClock:    func(context.Context, remoteHost, time.Time) error { return nil },
		authorizedKey: func(string) (string, error) { return "ssh-ed25519 adopter", nil },
		now:           time.Now,
	})
	return commands, provisioned, err
}

func TestRunRefusesMacWithoutLoginBeforeProvisioning(t *testing.T) {
	t.Parallel()

	commands, provisioned, err := addMac(t, "112")
	assertDiagnosticCode(t, err, DiagnosticNoGUILogin)
	if !strings.Contains(err.Error(), "nobody is logged in as fixture on this Mac's screen") {
		t.Fatalf("error = %v, want the missing login", err)
	}
	if provisioned {
		t.Fatal("mesh add prepared Tailscale on a Mac that cannot run Mesh")
	}
	if want := []string{"uname -s; uname -m", "/bin/sh -s"}; !slices.Equal(commands, want) {
		t.Fatalf("commands = %q, want %q", commands, want)
	}
}

func TestRunGoesOnWithoutAnAnswerAboutTheLogin(t *testing.T) {
	t.Parallel()

	for _, status := range []string{"0", "1", "125", "127"} {
		if _, provisioned, err := addMac(t, status); !provisioned {
			t.Fatalf("launchctl status %s stopped mesh add: %v", status, err)
		}
	}
}
