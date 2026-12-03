package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/daemon"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/machinename"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/testenv"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/worker"
)

func TestListCatalogBudgetStartsAfterAuthenticatedSetup(t *testing.T) {
	for _, test := range []struct {
		name  string
		delay time.Duration
		ended bool
	}{
		{name: "fast empty control"},
		{name: "slow healthy empty", delay: defaultCatalogTimeout + 150*time.Millisecond},
		{name: "slow healthy ended", delay: defaultCatalogTimeout + 150*time.Millisecond, ended: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("SHELL", "/bin/sh")
			t.Setenv("MESH_CONFIG_DIR", t.TempDir())
			clientState := compactSocketTempDir(t)
			t.Setenv("MESH_STATE_DIR", clientState)
			host := nativeCatalogHost(t, test.delay, 0, test.ended)
			if err := SaveHost(host); err != nil {
				t.Fatal(err)
			}
			cache, err := OpenCatalogCache(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cache.Close() }()
			if _, err := cache.Save(t.Context(), host, []protocol.SessionInfo{{ID: "OLD1", HostID: host.ID, Command: []string{"cached-fixture"}, State: "detached", CreatedAt: time.Now()}}); err != nil {
				t.Fatal(err)
			}
			stdout, stderr, err := executeCommand(t, Dependencies{}, "ls", "--all")
			if err != nil || strings.Contains(stderr, "unavailable") || strings.Contains(stdout, "OLD1") {
				t.Fatalf("healthy authenticated catalog became stale: error=%v stderr=%q cached-row=%v", err, stderr, strings.Contains(stdout, "OLD1"))
			}
			rows, err := cache.Load(t.Context(), host)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if test.ended {
				want++
			}
			if len(rows) != want {
				t.Fatalf("settled cached row count=%d, want=%d", len(rows), want)
			}
			for _, row := range rows {
				if row.HostID != host.ID || row.ID != "OLD1" && row.ID != "7K3D" || row.ID == "OLD1" && row.State != "interrupted" || row.ID == "7K3D" && row.State != "exited" {
					t.Fatal("cache did not settle authoritative host session states")
				}
			}
			hosts, err := LoadHosts()
			if err != nil || len(hosts) != 1 || hosts[0].ID != host.ID || hosts[0].MachineName != "fixture" || hosts[0].NameRevision != 1 {
				t.Fatal("listing lost the authenticated destination declaration", err)
			}
			t.Logf("setup delay=%s, native authoritative rows=%d, stale diagnostics=0", test.delay, len(rows)-1)
		})
	}
}

func nativeCatalogHost(t *testing.T, setupDelay, replyDelay time.Duration, ended bool) HostRecord {
	t.Helper()
	return nativeCatalogHostWithSessions(t, setupDelay, replyDelay, ended, 0)
}

func nativeCatalogHostWithSessions(t *testing.T, setupDelay, replyDelay time.Duration, ended bool, count int) HostRecord {
	t.Helper()
	state := compactSocketTempDir(t)
	host, key, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := machinename.Open(t.Context(), state, host.ID, "fixture"); err != nil {
		t.Fatal(err)
	}
	client, _, err := identity.LoadOrCreate(os.Getenv("MESH_STATE_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	if err := identity.ApproveDevice(t.Context(), state, client.ID); err != nil {
		t.Fatal(err)
	}
	if ended {
		dir := filepath.Join(state, "s", "7K3D")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		code := 0
		now := time.Now()
		if err := worker.WriteMeta(dir, worker.Meta{ID: "7K3D", Command: []string{"native-fixture"}, Cwd: state, PID: os.Getpid(), State: worker.StateExited, CreatedAt: now, ExitedAt: &now, ExitCode: &code}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range count {
		dir := filepath.Join(state, "s", fmt.Sprintf("%04d", i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		code := 0
		now := time.Now()
		command := []string{"sh", "-c", strings.Repeat("x", 32<<10)}
		testenv.SeedJSON(t, paths.Meta(dir), worker.Meta{ID: fmt.Sprintf("%04d", i), Command: command, Cwd: state, PID: os.Getpid(), State: worker.StateExited, CreatedAt: now, ExitedAt: &now, ExitCode: &code})
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = daemon.Run(ctx, daemon.Config{StateDir: state})
	}()
	t.Cleanup(func() {
		stopNativeCatalogHost(t, cancel, done, &runErr)
	})
	socket := daemon.SocketPath(state)
	for {
		conn, err := net.DialTimeout("unix", socket, 50*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		select {
		case <-done:
			t.Fatal("native catalog daemon stopped before readiness", runErr)
		case <-ctx.Done():
			t.Fatal("native catalog daemon did not become ready", ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	auth := &transport.Authentication{Key: key, Authorize: func(id string) bool { return identity.GrantedIdentity(state, id) }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timer := time.NewTimer(setupDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
		_ = transport.ServeWithOptions(w, r, transport.ServeOptions{Auth: auth}, func(ctx context.Context, peer transport.Conn) error {
			stream, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
			if err != nil {
				return fmt.Errorf("connect native fixture daemon: %w", err)
			}
			local, err := transport.NewStreamConn(stream)
			if err != nil {
				_ = stream.Close()
				return fmt.Errorf("wrap native fixture stream: %w", err)
			}
			defer func() { _ = local.Close() }()
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				_ = relayCatalogRequests(ctx, local, peer, replyDelay)
				_ = local.Close()
				_ = peer.Close()
			}()
			err = relayCatalogFrames(peer, local)
			_ = local.Close()
			_ = peer.Close()
			<-finished
			return err
		})
	}))
	t.Cleanup(server.Close)
	return HostRecord{MachineName: "cached-fixture", ID: host.ID, MeshIdentity: host.ID, TailscaleName: "fixture.example.ts.net", Addresses: []string{"127.0.0.1"}, Endpoint: "ws" + strings.TrimPrefix(server.URL, "http") + "/mesh"}
}

func stopNativeCatalogHost(t *testing.T, cancel context.CancelFunc, done <-chan struct{}, runErr *error) {
	t.Helper()
	cancel()
	// Large catalog teardown must finish; its duration is not a speed assertion.
	select {
	case <-done:
		if *runErr != nil {
			t.Error(*runErr)
		}
	case <-time.After(2 * time.Minute):
		t.Error("native catalog daemon did not stop")
	}
}

func relayCatalogFrames(target, source transport.Conn) error {
	for {
		frame, err := source.ReadFrame()
		if err != nil {
			return fmt.Errorf("read native fixture frame: %w", err)
		}
		if err := target.WriteFrame(frame); err != nil {
			return fmt.Errorf("write native fixture frame: %w", err)
		}
	}
}

func relayCatalogRequests(ctx context.Context, target, source transport.Conn, delay time.Duration) error {
	for {
		frame, err := source.ReadFrame()
		if err != nil {
			return fmt.Errorf("read native fixture request: %w", err)
		}
		request, err := protocol.DecodeControl(frame.Payload)
		if err != nil {
			return fmt.Errorf("decode native fixture request: %w", err)
		}
		if request.Type == protocol.TypeList {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return fmt.Errorf("delay native fixture reply: %w", ctx.Err())
			}
		}
		if err := target.WriteFrame(frame); err != nil {
			return fmt.Errorf("write native fixture request: %w", err)
		}
	}
}

func TestListCatalogReplyDeadlineStillReportsStale(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup time.Duration
		reply time.Duration
		flags []string
	}{
		{name: "default reply deadline", setup: defaultCatalogTimeout + 150*time.Millisecond, reply: defaultCatalogTimeout + 150*time.Millisecond},
		{name: "explicit reply deadline", setup: 100 * time.Millisecond, reply: 100 * time.Millisecond, flags: []string{"--timeout", "40ms"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("MESH_CONFIG_DIR", t.TempDir())
			t.Setenv("MESH_STATE_DIR", compactSocketTempDir(t))
			host := nativeCatalogHost(t, test.setup, test.reply, false)
			if err := SaveHost(host); err != nil {
				t.Fatal(err)
			}
			cache, err := OpenCatalogCache(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cache.Close() }()
			if _, err := cache.Save(t.Context(), host, []protocol.SessionInfo{{ID: "OLD1", HostID: host.ID, Command: []string{"cached-fixture"}, State: "detached", CreatedAt: time.Now()}}); err != nil {
				t.Fatal(err)
			}
			stdout, stderr, err := executeCommand(t, Dependencies{}, append([]string{"ls"}, test.flags...)...)
			if err != nil || !strings.Contains(stderr, "context deadline exceeded; cached rows are stale") || !strings.Contains(stdout, "OLD1") {
				t.Fatalf("slow reply lost stale diagnostics: error=%v stderr=%q cached-row=%v", err, stderr, strings.Contains(stdout, "OLD1"))
			}
			rows, err := cache.Load(t.Context(), host)
			if err != nil || len(rows) != 1 || rows[0].ID != "OLD1" || rows[0].State != "detached" {
				t.Fatal("failed reply changed cached authority", err)
			}
		})
	}
}

func TestListCatalogRejectsChangedAuthenticatedIdentity(t *testing.T) {
	for _, pin := range []bool{false, true} {
		t.Run(map[bool]string{false: "host.info identity", true: "authenticated signing pin"}[pin], func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("MESH_CONFIG_DIR", t.TempDir())
			t.Setenv("MESH_STATE_DIR", compactSocketTempDir(t))
			host := nativeCatalogHost(t, 0, 0, false)
			other, _, err := identity.LoadOrCreate(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if pin {
				host.MeshIdentity = other.ID
			} else {
				host.ID = other.ID
			}
			rows, err := listRemoteHost(t.Context(), host, dialControlHost, HostQueryBudget{Setup: remoteConnectTimeout, Reply: defaultCatalogTimeout})
			if err == nil || len(rows) != 0 {
				t.Fatal("changed host identity yielded authoritative rows")
			}
		})
	}
}

func TestListCatalogSetupBudgetAndParentDeadline(t *testing.T) {
	for _, parentDeadline := range []bool{false, true} {
		t.Run(map[bool]string{false: "setup budget", true: "parent deadline"}[parentDeadline], func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("MESH_CONFIG_DIR", t.TempDir())
			t.Setenv("MESH_STATE_DIR", compactSocketTempDir(t))
			host := nativeCatalogHost(t, 200*time.Millisecond, 0, false)
			ctx := t.Context()
			budget := HostQueryBudget{Setup: 20 * time.Millisecond, Reply: defaultCatalogTimeout}
			if parentDeadline {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
				budget.Setup = remoteConnectTimeout
			}
			rows, err := listRemoteHost(ctx, host, dialControlHost, budget)
			if !errors.Is(err, context.DeadlineExceeded) || len(rows) != 0 {
				t.Fatal("setup or parent deadline did not bound authentication", err)
			}
		})
	}
}
