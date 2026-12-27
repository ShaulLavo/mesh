package daemon

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSSHPoolRefusesUnsafeStateAndPreservesOtherEntries(t *testing.T) {
	state := compactSocketTempDir(t)
	refuse := func() {
		t.Helper()
		if listener, err := listenSSHPool(state); err == nil {
			_ = listener.Close()
			t.Fatal("published a listener at an unsafe location")
		}
	}
	if err := os.Chmod(state, 0777); err != nil { //nolint:gosec // exercise unsafe state rejection
		t.Fatal(err)
	}
	refuse()
	if err := os.Chmod(state, 0700); err != nil { //nolint:gosec // restore private fixture
		t.Fatal(err)
	}
	path := SSHPoolPath(state)
	target := filepath.Join(state, "other")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	refuse()
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Fatalf("replaced symlink: %q, %v", got, err)
	}
}

func TestSSHPoolFailedStartClosesFirstRequest(t *testing.T) {
	state := compactSocketTempDir(t)
	closePool := activateSSHPool(t.Context(), state, filepath.Join(state, "missing"), nil)
	defer func() {
		closed := make(chan struct{})
		go func() { closePool(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Fatal("failed exec left a blocking listener on daemon shutdown")
		}
	}()
	for range 2 {
		conn, err := net.DialTimeout("unix", SSHPoolPath(state), time.Second*10)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, err = conn.Read(make([]byte, 1))
		_ = conn.Close()
		if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("failed exec left a request hanging: %v", err)
		}
	}
}

func TestSSHPoolAcceptErrorWithdrawsListener(t *testing.T) {
	state := compactSocketTempDir(t)
	listener, err := listenSSHPool(state)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	path := SSHPoolPath(state)
	queued, err := net.DialTimeout("unix", path, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = queued.Close() }()
	// A deadline forces a non-close accept failure with a real request queued.
	if err := listener.SetDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	serveSSHPool(t.Context(), listener.UnixListener, "", nil)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("accept loop left an unserved socket: %v", err)
	}
	_ = queued.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err = queued.Read(make([]byte, 1))
	if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("queued connection was not closed: %v", err)
	}
}
