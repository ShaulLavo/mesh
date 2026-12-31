package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"testing"

	"github.com/shaul/mesh/internal/testenv"
	"golang.org/x/crypto/ssh"
)

func TestSSHPipeOutputFailure(t *testing.T) {
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("no /dev/full device")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = full.Close() })
	input, output := attachmentReportFiles(t)
	for _, tc := range []struct {
		name           string
		stdout, stderr *os.File
		code           int
		waitForAbort   bool
	}{
		{"stdout", full, output, 0, false},
		{"stderr", output, full, 0, false},
		{"both", full, full, 0, false},
		{"command failed", full, output, 7, false},
		{"owner disconnected", output, full, 0, true},
	} {
		deps := Dependencies{Stdin: input, Stdout: tc.stdout, Stderr: tc.stderr}
		err := runSSHOutputRelay(t, deps, tc.code, tc.waitForAbort)
		if _, status := StatusCode(err); status || !errors.Is(err, syscall.ENOSPC) {
			t.Errorf("%s: got %v, want ENOSPC", tc.name, err)
		}
	}
}

func TestSSHPipeOutputStatus(t *testing.T) {
	input, output := attachmentReportFiles(t)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	for _, stdout := range []*os.File{output, writer} {
		deps := Dependencies{Stdin: input, Stdout: stdout, Stderr: output}
		if err := runSSHOutputRelay(t, deps, 0, false); err != nil {
			t.Errorf("%s: success returned %v", stdout.Name(), err)
		}
		err := runSSHOutputRelay(t, deps, 7, false)
		if code, ok := StatusCode(err); !ok || code != 7 {
			t.Errorf("%s: got %v, want status 7", stdout.Name(), err)
		}
	}
}

// The owner can finish before the client has written the buffered output.
func runSSHOutputRelay(t *testing.T, deps Dependencies, code int, waitForAbort bool) error {
	t.Helper()
	pipes, err := newSSHCommandPipes()
	if err != nil {
		t.Fatal(err)
	}
	defer closeSSHFiles(pipes.files)
	for _, stream := range pipes.remote[1:] {
		if _, err := stream.WriteString("hello\n"); err != nil {
			t.Fatal(err)
		}
	}
	closeSSHFiles(pipes.remote)
	aborted, abort := context.WithTimeout(t.Context(), testenv.HangTimeout)
	defer abort()
	result := func() (sshHelperResult, error) {
		if !waitForAbort {
			return sshHelperResult{Code: code}, nil
		}
		<-aborted.Done()
		if errors.Is(aborted.Err(), context.DeadlineExceeded) {
			t.Fatal("write failure did not abort the owner")
		}
		return sshHelperResult{}, io.EOF
	}
	app := application{dependencies: deps}
	return app.relaySSHPipes(t.Context(), pipes, sshPipeOwner{
		result: result, signal: func(ssh.Signal) {}, abort: abort,
	})
}
