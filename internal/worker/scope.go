package worker

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"slices"

	"github.com/shaul/mesh/internal/userscope"
)

const (
	ScopeGateFlag      = "await-scope"
	scopePlaced   byte = 1
)

func sessionScopeUnit(id string) string {
	return "mesh-session-" + id + ".scope"
}

func sessionScope(id string) userscope.Scope {
	return userscope.Scope{Unit: sessionScopeUnit(id), Description: "Mesh session " + id}
}

// A daemonless job cannot offer a durable session until its worker is in
// app.slice. Keep the command behind a one-byte gate so a failed placement
// is a definite pre-dispatch failure, including for recovery transactions.
func startInScope(ctx context.Context, cmd *exec.Cmd, id string) error {
	read, write, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("prepare session scope: %w", err)
	}
	defer write.Close() //nolint:errcheck // child reads one byte
	cmd.Stdin = read
	cmd.Args = slices.Insert(cmd.Args, 2, "--"+ScopeGateFlag)
	err = cmd.Start()
	_ = read.Close()
	if err != nil {
		return fmt.Errorf("start worker for placement: %w", err)
	}
	if err := userscope.Place(ctx, sessionScope(id), cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("cannot place the session outside the calling job. Run mesh daemon install on this host and retry. %w", err)
	}
	if _, err := write.Write([]byte{scopePlaced}); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("release session after placement: %w", err)
	}
	return nil
}

// IsolateSession keeps systemd-oomd from taking every session with a single
// runaway command. The host daemon already supplies a stable lifetime when
// a private memory group is unavailable.
func IsolateSession(id string, gated bool) error {
	if gated {
		var status [1]byte
		if _, err := io.ReadFull(os.Stdin, status[:]); err != nil || status[0] != scopePlaced {
			return fmt.Errorf("session %s did not receive placement confirmation", id)
		}
		return nil
	}
	if err := userscope.Place(context.Background(), sessionScope(id), os.Getpid()); err != nil {
		log.Printf("worker: %v", err)
	}
	return nil
}
