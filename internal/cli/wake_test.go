package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	meshdaemon "github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/machinename"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/testenv"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/wake"
)

func TestExplicitSessionIntentWakesAnUnavailableHost(t *testing.T) {
	for _, args := range [][]string{
		{"pc", "--", "/bin/true"}, {"pc", "-r"},
		{"HOST_ID", "--", "/bin/true"}, {"HOST_ID", "-r"},
		{"7K3D"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			testWakeSessionIntent(t, args)
		})
	}
}

func testWakeSessionIntent(t *testing.T, args []string) {
	t.Helper()
	host := setupCommandTestHost(t)
	args = slices.Clone(args)
	if args[0] == "HOST_ID" {
		args[0] = host.host.ID
	}
	saveWakeSessionCache(t, host)
	awake, wakes := false, 0
	_, _, err := executeCommand(t, Dependencies{
		DialHost: func(ctx context.Context, target HostRecord) (transport.Conn, error) {
			if !awake {
				return nil, errors.New("host unavailable")
			}
			return host.dial(ctx, target)
		},
		Wake: func(context.Context, HostRecord) error {
			wakes++
			awake = true
			return nil
		},

		DialControl: func(ctx context.Context, target HostRecord) (transport.Conn, error) {
			if !awake {
				return nil, errors.New("host unavailable")
			}
			return host.dial(ctx, target)
		},
	}, args...)
	if err != nil {
		t.Fatal(err)
	}
	if wakes != 1 || host.eventCount(protocol.TypeAttach) != 1 {
		t.Fatalf("wake calls=%d, events=%v", wakes, host.recorded())
	}
	wantCreates := 0
	if len(args) > 2 {
		wantCreates = 1
	}
	if host.eventCount(protocol.TypeCreate) != wantCreates {
		t.Fatalf("create calls=%d, want %d", host.eventCount(protocol.TypeCreate), wantCreates)
	}
}

func TestCatalogPollingNeverWakesUnavailableHosts(t *testing.T) {
	host := setupCommandTestHost(t)
	saveWakeSessionCache(t, host)
	wakes := 0
	dependencies := Dependencies{
		DialHost: func(context.Context, HostRecord) (transport.Conn, error) {
			return nil, errors.New("host unavailable")
		},
		Wake: func(context.Context, HostRecord) error { wakes++; return nil },

		DialControl: func(context.Context, HostRecord) (transport.Conn, error) {
			return nil, errors.New("host unavailable")
		},
	}
	for range 3 {
		_, _, err := executeCommand(t, dependencies, "ls", "--timeout", "20ms")
		if err != nil {
			t.Fatal(err)
		}
	}
	if wakes != 0 {
		t.Fatalf("catalog polling woke the host %d times", wakes)
	}
}

func TestFailedSessionCreationDoesNotWakeOrRetryTheCommand(t *testing.T) {
	host := setupCommandTestHost(t)
	host.createError = "worker startup failed"
	wakes := 0
	_, _, err := executeCommand(t, Dependencies{
		DialHost: host.dial, DialControl: host.dial,
		Wake: func(context.Context, HostRecord) error { wakes++; return nil },
	}, "pc", "--", "/bin/true")
	if err == nil || !strings.Contains(err.Error(), host.createError) {
		t.Fatalf("create error=%v", err)
	}
	if wakes != 0 || host.eventCount(protocol.TypeCreate) != 1 {
		t.Fatalf("wake calls=%d, events=%v", wakes, host.recorded())
	}
}

func TestColdBootResumeDoesNotCreateANewSession(t *testing.T) {
	host := setupCommandTestHost(t)
	awake, wakes := false, 0
	_, _, err := executeCommand(t, Dependencies{
		DialHost: func(ctx context.Context, target HostRecord) (transport.Conn, error) {
			if !awake {
				return nil, errors.New("host unavailable")
			}
			return host.dial(ctx, target)
		},
		Wake: func(context.Context, HostRecord) error {
			wakes++
			awake = true
			host.sessionState = "interrupted"
			return nil
		},

		DialControl: func(ctx context.Context, target HostRecord) (transport.Conn, error) {
			if !awake {
				return nil, errors.New("host unavailable")
			}
			return host.dial(ctx, target)
		},
	}, host.host.ID, "-r")
	if err == nil || !strings.Contains(err.Error(), "no active sessions") {
		t.Fatalf("resume error=%v", err)
	}
	if wakes != 1 || host.eventCount(protocol.TypeCreate) != 0 || host.eventCount(protocol.TypeAttach) != 0 {
		t.Fatalf("wake calls=%d, events=%v", wakes, host.recorded())
	}
}

func TestWakePermissionCommandsOnlyConfigureTheLocalDaemon(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		t.Run(map[bool]string{false: "deny", true: "allow"}[allowed], func(t *testing.T) {
			testWakePermissionCommand(t, allowed)
		})
	}
}

func testWakePermissionCommand(t *testing.T, allowed bool) {
	t.Helper()
	stateDir := compactSocketTempDir(t)
	t.Setenv("MESH_STATE_DIR", stateDir)
	listener, err := net.Listen("unix", meshdaemon.SocketPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close() //nolint:errcheck // test resource cleanup
	type result struct {
		request protocol.Control
		err     error
	}
	done := make(chan result, 1)
	go func() {
		request, err := serveWakePermissionRequest(listener)
		done <- result{request, err}
	}()
	verb := map[bool]string{false: "deny", true: "allow"}[allowed]
	armed := 0
	stdout, _, err := executeCommand(t, Dependencies{
		DialHost: func(context.Context, HostRecord) (transport.Conn, error) {
			t.Error("wake permission command dialed a remote host")
			return nil, errors.New("unexpected remote dial")
		},
		ArmWake: func(_ context.Context, _ io.Writer, arm bool) (wake.ArmState, bool, error) {
			if arm != allowed {
				t.Errorf("armed=%t, want %t", arm, allowed)
			}
			armed++
			return wake.ArmState{}, false, nil
		},

		DialControl: func(context.Context, HostRecord) (transport.Conn, error) {
			t.Error("wake permission command dialed a remote host")
			return nil, errors.New("unexpected remote dial")
		},
	}, "wake", verb)
	if err != nil {
		t.Fatal(err)
	}
	response := <-done
	if response.err != nil {
		t.Fatal(response.err)
	}
	if response.request.Type != protocol.TypeWakeConfigure || response.request.WakeAllowed == nil || *response.request.WakeAllowed != allowed {
		t.Fatalf("wake permission request = %#v", response.request)
	}
	want := "Wake permission disabled on this host"
	if allowed {
		want = "Wake permission saved; waking is unavailable until a wired network is discovered"
	}
	if !strings.Contains(stdout, want) {
		t.Fatalf("wake %s output = %q, want %q", verb, stdout, want)
	}
	if armed != 1 {
		t.Fatalf("NIC configured %d times, want 1", armed)
	}
}

// A grant is a promise that the host wakes. When the NIC cannot be armed there
// is nothing to promise, so the daemon must never be asked for one.
func TestWakeAllowDoesNotGrantWhenTheNICCannotBeArmed(t *testing.T) {
	stateDir := compactSocketTempDir(t)
	t.Setenv("MESH_STATE_DIR", stateDir)
	listener, err := net.Listen("unix", meshdaemon.SocketPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close() //nolint:errcheck // test resource cleanup
	granted := make(chan struct{}, 1)
	go func() {
		if _, err := serveWakePermissionRequest(listener); err == nil {
			granted <- struct{}{}
		}
	}()
	_, _, err = executeCommand(t, Dependencies{
		ArmWake: func(context.Context, io.Writer, bool) (wake.ArmState, bool, error) {
			return wake.ArmState{}, true, errors.New("no magic packet support")
		},
	}, "wake", "allow")
	if err == nil || !strings.Contains(err.Error(), "no magic packet support") {
		t.Fatalf("wake allow error = %v, want the arming failure", err)
	}
	select {
	case <-granted:
		t.Fatal("wake allow asked the daemon for a grant after arming failed")
	default:
	}
}

func serveWakePermissionRequest(listener net.Listener) (protocol.Control, error) {
	stream, err := listener.Accept()
	if err != nil {
		return protocol.Control{}, err
	}
	defer stream.Close() //nolint:errcheck // test resource cleanup
	conn, err := transport.NewStreamConn(stream)
	if err != nil {
		return protocol.Control{}, err
	}
	frame, err := conn.ReadFrame()
	if err != nil {
		return protocol.Control{}, err
	}
	request, err := protocol.DecodeControl(frame.Payload)
	if err != nil {
		return protocol.Control{}, err
	}
	return request, conn.WriteFrame(mustCommandControlFrame(protocol.Control{
		Type: protocol.TypeWakeConfigured, RequestID: request.RequestID,
	}))
}

func saveWakeSessionCache(t *testing.T, host *commandTestHost) {
	t.Helper()
	cache, err := OpenCatalogCache(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close() //nolint:errcheck // test resource cleanup
	if _, err := cache.Save(context.Background(), host.host, []protocol.SessionInfo{{
		ID: "7K3D", HostID: host.host.ID, State: "running", Command: []string{"bash"}, CreatedAt: commandTestTime,
	}}); err != nil {
		t.Fatal(err)
	}
}

// sleepingHost answers only after a wake, under the name it owns by then.
func sleepingHost(host *commandTestHost, answersAs string) (Dependencies, *int) {
	wakes := 0
	dial := func(ctx context.Context, target HostRecord) (transport.Conn, error) {
		if wakes == 0 {
			return nil, errors.New("host unavailable")
		}
		return host.dial(ctx, target)
	}
	return Dependencies{
		DialHost: dial, DialControl: dial,
		Wake: func(context.Context, HostRecord) error {
			wakes++
			if host.host.MachineName != answersAs {
				host.host.MachineName, host.host.NameRevision = answersAs, 2
			}
			return nil
		},
	}, &wakes
}

// declareLocalName stands in for this machine's daemon and returns its host ID.
func declareLocalName(t *testing.T, name string) string {
	t.Helper()
	var owner identity.Host
	ready := make(chan struct{})
	socket, _ := startDaemonControlServer(t, 64, func(conn transport.Conn, request protocol.Control) error {
		<-ready
		response := protocol.Control{Type: protocol.TypeError, RequestID: request.RequestID, Message: "not part of this fixture"}
		if request.Type == protocol.TypeHostInfo {
			response = protocol.Control{Type: protocol.TypeHostInfoResult, RequestID: request.RequestID, Host: &protocol.HostInfo{
				ID: owner.ID, MeshIdentity: owner.ID, MachineName: name, NameRevision: 1,
			}}
		}
		return writeDaemonControl(conn, response)
	})
	stateDir := filepath.Dir(socket)
	t.Setenv("MESH_STATE_DIR", stateDir)
	var err error
	if owner, _, err = identity.LoadOrCreate(stateDir); err != nil {
		t.Fatal(err)
	}
	close(ready)
	return owner.ID
}

// storeLocalName leaves only the stored name: this machine's daemon is down.
func storeLocalName(t *testing.T, name string) string {
	t.Helper()
	stateDir := compactSocketTempDir(t)
	t.Setenv("MESH_STATE_DIR", stateDir)
	owner, _, err := identity.LoadOrCreate(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := machinename.Open(t.Context(), stateDir, owner.ID, name); err != nil {
		t.Fatal(err)
	}
	return owner.ID
}

var namedIntents = [][]string{
	{"wake", "pc"}, {"pc", "--", "/bin/true"}, {"pc", "-r"},
	{"--host", "pc", "--", "/bin/true"}, {"--host", "pc", "-r"},
}

func requireSharedNameRefusal(t *testing.T, err error, host *commandTestHost, owner string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "is shared by hosts") || !strings.Contains(err.Error(), owner) || !strings.Contains(err.Error(), host.host.ID) {
		t.Fatalf("error = %v, want a refusal that names both hosts", err)
	}
	for _, event := range host.recorded() {
		if event != protocol.TypeHostInfo {
			t.Fatalf("event %q reached a host with an ambiguous name", event)
		}
	}
}

// This machine's own name isn't in the host book. A name it shares with a
// sleeping host is ambiguous before anything is sent.
func TestNameSharedWithThisMachineWakesNothing(t *testing.T) {
	for source, declare := range map[string]func(*testing.T, string) string{"daemon": declareLocalName, "stored": storeLocalName} {
		for _, args := range namedIntents {
			t.Run(source+" "+strings.Join(args, " "), func(t *testing.T) {
				host := setupCommandTestHost(t)
				owner := declare(t, "pc")
				dependencies, wakes := sleepingHost(host, "pc")
				_, _, err := executeCommand(t, dependencies, args...)
				requireSharedNameRefusal(t, err, host, owner)
				if *wakes != 0 {
					t.Fatalf("an ambiguous name woke the host %d times", *wakes)
				}
				_, _, err = executeCommand(t, dependencies, "wake", host.host.ID)
				if err != nil || *wakes != 1 {
					t.Fatalf("exact host ID = %v, wake calls=%d; want one wake", err, *wakes)
				}
			})
		}
	}
}

// The check after the wake sees the stored name too.
func TestNameTakenByThisMachineDuringTheWakeIsRefused(t *testing.T) {
	for _, args := range namedIntents {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			host := setupCommandTestHost(t)
			dependencies, wakes := sleepingHost(host, "pc")
			send, owner := dependencies.Wake, ""
			dependencies.Wake = func(ctx context.Context, target HostRecord) error {
				owner = storeLocalName(t, "pc") //nolint:contextcheck // the fixture lives as long as the test
				return send(ctx, target)
			}
			_, _, err := executeCommand(t, dependencies, args...)
			requireSharedNameRefusal(t, err, host, owner)
			if *wakes != 1 {
				t.Fatalf("wake calls=%d, want 1", *wakes)
			}
		})
	}
}

func TestUnreadableLocalNameStopsNamesButNotExactIDs(t *testing.T) {
	for _, args := range namedIntents {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			host := setupCommandTestHost(t)
			storeLocalName(t, "study")
			if err := os.WriteFile(filepath.Join(os.Getenv("MESH_STATE_DIR"), "machine-name.json"), []byte("{"), 0o600); err != nil { //nolint:gosec // the fixture's own state directory
				t.Fatal(err)
			}
			dependencies, wakes := sleepingHost(host, "pc")
			_, _, err := executeCommand(t, dependencies, args...)
			if err == nil || !strings.Contains(err.Error(), "machine name state") || !strings.Contains(err.Error(), host.host.ID) {
				t.Fatalf("error = %v, want the read failure and the exact host ID", err)
			}
			if *wakes != 0 || len(host.recorded()) != 0 {
				t.Fatalf("wake calls=%d, events=%v; want none", *wakes, host.recorded())
			}
			_, _, err = executeCommand(t, dependencies, "wake", host.host.ID)
			if err != nil || *wakes != 1 {
				t.Fatalf("exact host ID = %v, wake calls=%d; want one wake", err, *wakes)
			}
		})
	}
}

// The first answer already carries the name. It is checked and kept even when
// no second connection succeeds.
func TestWakeChecksTheNameInTheFirstAnswer(t *testing.T) {
	f := namedDestination(t)
	if err := SaveHost(f.host); err != nil {
		t.Fatal(err)
	}
	conn, _, err := openVerifiedHostInfo(t.Context(), f.host, dialControlHost)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if _, _, err := f.names.Rename(t.Context(), f.host.ID, "renamed", 1); err != nil {
		t.Fatal(err)
	}
	_, _, err = executeCommand(t, Dependencies{DialControl: func(context.Context, HostRecord) (transport.Conn, error) {
		return nil, errors.New("no second connection")
	}}, "wake", "destination")
	if err == nil || !strings.Contains(err.Error(), "changed on the destination") || !strings.Contains(err.Error(), f.host.ID) {
		t.Fatalf("wake = %v, want a refusal that names the exact host ID", err)
	}
	hosts, err := LoadHosts()
	if err != nil || len(hosts) != 1 || hosts[0].MachineName != "renamed" {
		t.Fatalf("known hosts = %+v, %v; want the new name", hosts, err)
	}
}

func TestMachineNameWakesItsStoredHost(t *testing.T) {
	host := setupCommandTestHost(t)
	dependencies, wakes := sleepingHost(host, "pc")
	stdout, _, err := executeCommand(t, dependencies, "wake", "pc")
	if err != nil {
		t.Fatal(err)
	}
	if *wakes != 1 || !strings.Contains(stdout, "woke pc") {
		t.Fatalf("wake calls=%d, output=%q", *wakes, stdout)
	}
	if got := host.recorded(); len(got) != 1 || got[0] != protocol.TypeHostInfo {
		t.Fatalf("events after waking = %v, want only the name check", got)
	}
}

// The name a sleeping host was stored under may be outdated. Nothing beyond the
// wake itself happens on a host that answers with another one.
func TestWokenHostWithAnotherNameIsRefusedBeforeAnythingElse(t *testing.T) {
	for _, args := range namedIntents {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			host := setupCommandTestHost(t)
			dependencies, wakes := sleepingHost(host, "study")
			stdout, _, err := executeCommand(t, dependencies, args...)
			if err == nil || !strings.Contains(err.Error(), host.host.ID) {
				t.Fatalf("error = %v, want a refusal that names the exact host ID", err)
			}
			if *wakes != 1 || strings.Contains(stdout, "woke") {
				t.Fatalf("wake calls=%d, output=%q", *wakes, stdout)
			}
			for _, event := range host.recorded() {
				if event != protocol.TypeHostInfo {
					t.Fatalf("event %q reached a host with another name", event)
				}
			}
		})
	}
}

func TestWakeDenyAndListAgainstRealLocalDaemon(t *testing.T) {
	stateDir := compactSocketTempDir(t)
	configDir := t.TempDir()
	t.Setenv("MESH_STATE_DIR", stateDir)
	t.Setenv("MESH_CONFIG_DIR", configDir)

	daemonCtx, cancelDaemon := context.WithCancel(t.Context())
	daemonExited := make(chan struct{})
	var daemonErr error
	go func() {
		defer close(daemonExited)
		daemonErr = meshdaemon.Run(daemonCtx, meshdaemon.Config{
			StateDir:    stateDir,
			ConfigDir:   configDir,
			TailnetPort: 0,
			SSHPort:     0,
		})
	}()
	t.Cleanup(func() {
		cancelDaemon()
		select {
		case <-daemonExited:
		case <-time.After(testenv.HangTimeout):
		}
	})

	sockPath := meshdaemon.SocketPath(stateDir)
	deadline := time.Now().Add(testenv.HangTimeout)
	for {
		if info, err := os.Stat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			break
		}
		select {
		case <-daemonExited:
			t.Fatalf("local daemon exited early: %v", daemonErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("local daemon did not create %s", sockPath)
		}
		time.Sleep(15 * time.Millisecond)
	}

	stdout, _, err := executeCommand(t, Dependencies{
		ArmWake: func(context.Context, io.Writer, bool) (wake.ArmState, bool, error) {
			return wake.ArmState{}, false, nil
		},
	}, "wake", "deny")
	if err != nil {
		t.Fatalf("wake deny failed: %v", err)
	}
	if !strings.Contains(stdout, "Wake permission disabled") {
		t.Fatalf("wake deny stdout = %q, want 'Wake permission disabled'", stdout)
	}
	if _, _, err := executeCommand(t, Dependencies{}, "ls"); err != nil {
		t.Fatalf("ls against local daemon failed: %v", err)
	}
	if _, _, err := executeCommand(t, Dependencies{}, "ls", "--daemon"); err != nil {
		t.Fatalf("ls --daemon against local daemon failed: %v", err)
	}

	cancelDaemon()
	select {
	case <-daemonExited:
		if daemonErr != nil {
			t.Fatalf("local daemon shutdown failed: %v", daemonErr)
		}
	case <-time.After(testenv.HangTimeout):
		t.Fatal("local daemon did not shut down")
	}
}
