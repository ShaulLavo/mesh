package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/agentresume"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/worker"
)

// writeOrphanedSession plants a detached session, created after every other
// fixture, whose worker is gone while its command, this test, still runs.
func writeOrphanedSession(t *testing.T, id string) {
	t.Helper()
	writeLocalSessionDir(t, id, worker.StateDetached)
	dir, err := paths.SessionDir(id)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := worker.ReadMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.PID, meta.ProcessBirth = os.Getpid(), worker.CaptureProcessBirth(os.Getpid())
	meta.CreatedAt = commandTestTime.Add(time.Hour)
	if err := worker.WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	setWorkerProbe(t, func(socket string) error {
		if filepath.Base(filepath.Dir(socket)) == id {
			return syscall.ECONNREFUSED
		}
		return nil
	})
}

func TestAutomaticResumeSkipsAnOrphanedSession(t *testing.T) {
	setupLocalCommandTest(t)
	writeOrphanedSession(t, "91AZ")
	rows := unknownFixtureRows(t, "91AZ")
	if got := resumableRows(rows); len(got) != 0 {
		t.Fatalf("offered %+v for automatic resume", got)
	}
	_, _, err := executeCommand(t, Dependencies{}, "local", "-r")
	if err == nil || !strings.Contains(err.Error(), "session 91AZ was skipped") || !strings.Contains(err.Error(), "End that process first") {
		t.Fatalf("local resume beside an orphan only = %v", err)
	}

	writeLocalSessionDir(t, "7K3D", worker.StateDetached)
	rows = unknownFixtureRows(t, "91AZ")
	if got := resumableRows(rows); len(got) != 1 || got[0].ID != "7K3D" {
		t.Fatalf("automatic resume candidates = %+v, want the older usable shell", got)
	}
	current, err := Latest()
	if err != nil || current.ID != "7K3D" {
		t.Fatalf("latest = %s, %v, want 7K3D", current.ID, err)
	}
	// 7K3D has no socket here, so the attempt itself names the choice.
	if err := runWindowTake(t); err == nil || !strings.Contains(err.Error(), "7K3D") {
		t.Fatalf("--window --take = %v, want an attempt on 7K3D", err)
	}
}

func unknownFixtureRows(t *testing.T, first string) []protocol.SessionInfo {
	t.Helper()
	rows, err := localSessionRows()
	if err != nil {
		t.Fatal(err)
	}
	visible := windowSessionRows(rows)
	if len(visible) == 0 || visible[0].ID != first || displayState(visible[0]) != stateUnknown {
		t.Fatalf("window rows = %+v, want %s first and unknown", visible, first)
	}
	return rows
}

func runWindowTake(t *testing.T) error {
	t.Helper()
	master, screen, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close(); _ = screen.Close() })
	command := NewCommand(Dependencies{Stdin: screen, Stdout: screen, Stderr: screen,
		Containment: func(context.Context) []protocol.SessionIdentity { return nil },
		Terminal:    func() (TerminalIdentity, bool) { return TerminalIdentity{}, false },
	})
	command.SetArgs([]string{"--window", "--take"})
	return command.ExecuteContext(t.Context())
}

func unknownRemoteRows() []protocol.SessionInfo {
	usable := sessionInfoFor("7K3D", commandTestTime)
	usable.Command, usable.State = []string{"bash"}, worker.StateDetached
	orphaned := usable
	orphaned.ID, orphaned.CreatedAt = "91AZ", commandTestTime.Add(time.Hour)
	orphaned.UnknownReason = "its worker is gone but its command still runs as process 5000. End that process first"
	return []protocol.SessionInfo{orphaned, usable}
}

func TestRemoteResumeAndRemoveReadTheUnknownReason(t *testing.T) {
	host := setupCommandTestHost(t)
	host.listRows = unknownRemoteRows
	dependencies := Dependencies{DialHost: host.dial, DialControl: host.dial}
	if _, _, err := executeCommand(t, dependencies, "pc", "-r", "--raw"); err != nil {
		t.Fatal(err)
	}
	if got := host.attached().SessionID; got != "7K3D" {
		t.Fatalf("resume attached %s, want 7K3D", got)
	}
	_, _, err := executeCommand(t, dependencies, "rm", "91AZ")
	if err == nil || !strings.Contains(err.Error(), "still runs as process 5000") || host.eventCount(protocol.TypeRemove) != 0 {
		t.Fatalf("remove = %v, events %v", err, host.recorded())
	}
}

func TestAgentSessionListKeepsTheUnknownReason(t *testing.T) {
	rows := unknownRemoteRows()
	snapshot := agentSessionSnapshot{rows: liveAgentSessionRows(rows), freshness: agentapi.FreshnessLive}
	page, _ := agentSessionPage(rows[0].HostID, snapshot, agentSessionOptions{limit: 10}, nil)
	reasons := []string{page.Sessions[0].UnknownReason, page.Sessions[1].UnknownReason}
	if !slices.Equal(reasons, []string{rows[0].UnknownReason, ""}) {
		t.Fatalf("reasons = %q", reasons)
	}
}

func TestRemoteResumeNamesTheSkippedSessionAndWakesNothing(t *testing.T) {
	host := setupCommandTestHost(t)
	host.recoverTo = "5BCD"
	sleeping := sessionInfoFor("6CDE", commandTestTime)
	code := 0
	sleeping.Command, sleeping.State, sleeping.ExitCode = []string{"claude"}, worker.StateExited, &code
	sleeping.Hibernated = &recovery.Hibernation{Version: recovery.Version, At: commandTestTime, Reason: recovery.HibernateIdle, Provider: agentresume.Claude, ConversationID: "asleep"}
	orphaned := unknownRemoteRows()[0]
	host.listRows = func() []protocol.SessionInfo { return []protocol.SessionInfo{sleeping, orphaned} }
	dependencies := Dependencies{DialHost: host.dial, DialControl: host.dial}
	_, _, err := executeCommand(t, dependencies, "pc", "-r", "--raw")
	if err == nil || !strings.Contains(err.Error(), "session 91AZ was skipped") || !strings.Contains(err.Error(), orphaned.UnknownReason) {
		t.Fatalf("resume beside an unknown session only = %v", err)
	}
	if host.eventCount(protocol.TypeRecover) != 0 || host.attached().Type != "" {
		t.Fatalf("resume started something: %v", host.recorded())
	}

	host.listRows = func() []protocol.SessionInfo { return []protocol.SessionInfo{sleeping} }
	if _, _, err := executeCommand(t, dependencies, "pc", "-r", "--raw"); err != nil {
		t.Fatal(err)
	}
	if host.eventCount(protocol.TypeRecover) != 1 {
		t.Fatalf("an otherwise empty host did not wake its agent: %v", host.recorded())
	}
}
