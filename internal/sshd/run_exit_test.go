package sshd

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	charmssh "charm.land/ssh"
	"charm.land/wish/v2/testsession"
	gossh "golang.org/x/crypto/ssh"
)

func runPayload(t *testing.T, script string) string {
	t.Helper()
	request, err := json.Marshal(RunRequest{Args: []string{"/bin/sh", "-c", script}})
	if err != nil {
		t.Fatal(err)
	}
	return "run " + string(request)
}

// directRunServer reports each finished handler, so a test can tell a returned
// handler from a closed channel.
func directRunServer(t *testing.T) (*charmssh.Server, *gossh.ClientConfig, <-chan struct{}) {
	t.Helper()
	server, config := sessionTestServer(t, func(context.Context, Session) (int, error) { return 0, nil })
	handler := server.Handler
	finished := make(chan struct{})
	server.Handler = func(session charmssh.Session) { defer close(finished); handler(session) }
	return server, config, finished
}

func TestDirectExitStatusArrivesBeforeRetainedOutputEnds(t *testing.T) {
	server, config, finished := directRunServer(t)
	config.HostKeyCallback = gossh.InsecureIgnoreHostKey() //nolint:gosec // loopback fixture
	client, err := gossh.Dial("tcp", testsession.Listen(t, server), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	channel, requests, err := client.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	script := `exec 3<&0; (read -r line <&3; echo "late $line") & exit 7`
	ok, err := channel.SendRequest("exec", true, gossh.Marshal(struct{ Command string }{runPayload(t, script)}))
	if err != nil || !ok {
		t.Fatalf("start command: %t, %v", ok, err)
	}
	if status := awaitExitStatus(t, requests); status != 7 {
		t.Fatalf("exit status = %d, want 7", status)
	}
	if _, err := io.WriteString(channel, "input\n"); err != nil {
		t.Fatalf("write to the remaining process: %v", err)
	}
	output, err := io.ReadAll(channel)
	if err != nil || string(output) != "late input\n" {
		t.Fatalf("output after the exit status = %q, %v", output, err)
	}
	waitForSessionEnd(t, finished)
	if request, open := <-requests; open {
		t.Fatalf("unexpected %s request after the exit status", request.Type)
	}
}

func awaitExitStatus(t *testing.T, requests <-chan *gossh.Request) uint32 {
	t.Helper()
	select {
	case request, open := <-requests:
		if !open || request.Type != "exit-status" {
			t.Fatalf("first channel request = %+v, open %t", request, open)
		}
		var payload struct{ Status uint32 }
		if err := gossh.Unmarshal(request.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Status
	case <-time.After(5 * time.Second):
		t.Fatal("no exit status while a process held the output")
		return 0
	}
}

// A process that redirected its output holds no pipe, so only the group signal
// can end it. The leader dies on the SIGHUP that this process ignores.
func TestDirectDisconnectEndsRedirectedGroupMember(t *testing.T) {
	server, config, finished := directRunServer(t)
	client := testsession.New(t, server, config)
	pid := startBackgroundSleep(t, client, `(trap '' HUP; exec sleep 300 >/dev/null 2>&1) & echo $!; exec sleep 300`)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	waitForSessionEnd(t, finished)
	awaitRetainedExit(t, pid)
}

func TestDirectExitKeepsRedirectedBackgroundProcess(t *testing.T) {
	server, config, finished := directRunServer(t)
	client := testsession.New(t, server, config)
	pid := startBackgroundSleep(t, client, `sleep 300 >/dev/null 2>&1 & echo $!; exit 3`)
	assertExitStatus(t, client.Wait(), 3)
	waitForSessionEnd(t, finished)
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("a finished command ended its background process: %v", err)
	}
}

func startBackgroundSleep(t *testing.T, client *gossh.Session, script string) int {
	t.Helper()
	keepInputOpen(t, client)
	output, err := client.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(runPayload(t, script)); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(output).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func TestExitedStatusLeavesTheLeaderUnreaped(t *testing.T) {
	for script, want := range map[string]int{"exit 0": 0, "exit 7": 7, "exit 255": 255, "kill -TERM $$": 143, "kill -KILL $$": 137} {
		command := exec.Command("/bin/sh", "-c", script) //nolint:gosec // fixed test scripts
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		process := &directProcess{command: command, exited: make(chan struct{})}
		process.awaitLeader()
		if process.status != want || process.exitErr != nil {
			t.Errorf("%s: status %d, %v, want %d", script, process.status, process.exitErr, want)
		}
		if err := command.Wait(); command.ProcessState == nil {
			t.Errorf("%s: the leader was already reaped: %v", script, err)
		}
	}
}
