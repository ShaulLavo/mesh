package cli

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/identity"
	meshmcp "github.com/shaul/mesh/internal/mcp"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/worker"
)

func listMCPSessions(t *testing.T, host HostRecord, dial HostDialer) meshmcp.CallOutcome {
	t.Helper()
	pool := newMCPHostPool(dial, time.Now)
	defer pool.Close()
	controls := newMCPControls(&application{}, pool, "")
	out, err := controls.ListSessions(t.Context(), meshmcp.ListSessionsRequest{Host: host.ID, All: true, Detail: true, Limit: 100, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSessionSnapshotScope(t *testing.T) {
	host := sessionCacheHost(t)
	rows := sessionCacheRows(host, "full")
	full, _ := sessionCacheList(t, host, cacheLiveDial(host, rows), 0, "--detail")
	offline := listMCPSessions(t, host, cacheOffline)
	if !offline.IsError || len(offline.Envelope.Errors) != 1 || offline.Envelope.Errors[0].Code != agentapi.HostUnreachable {
		t.Errorf("MCP used a full catalog before any human observation: %+v", offline)
	}

	person := rows[2]
	person.Label = "human"
	dial := serviceRemoteDial(host, func(req protocol.Control) protocol.Control {
		if !req.HumanSessionOnly {
			t.Error("MCP requested the entire catalog")
		}
		return protocol.Control{Type: protocol.TypeListed, Sessions: []protocol.SessionInfo{person}}
	})
	live := listMCPSessions(t, host, dial)
	want, ok := live.Envelope.Data.(agentapi.SessionPage)
	if live.Envelope.Status != agentapi.StatusOK || !ok || len(want.Sessions) != 1 || want.Sessions[0].ID != person.ID {
		t.Fatal(live)
	}
	cached, _ := sessionCacheList(t, host, cacheOffline, 3, "--detail")
	if !reflect.DeepEqual(cached.Sessions, full.Sessions) {
		t.Errorf("CLI cache after human list = %+v, want %+v", cached.Sessions, full.Sessions)
	}
	cache, err := OpenCatalogCache(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.Close() }()
	base, err := cache.Load(t.Context(), host)
	if err != nil || len(base) != len(rows) || base[1].State != worker.StateDetached {
		t.Errorf("base catalog after human list = %+v, %v", base, err)
	}

	sessionCacheList(t, host, cacheLiveDial(host, rows), 0)
	offline = listMCPSessions(t, host, cacheOffline)
	page, ok := offline.Envelope.Data.(agentapi.SessionPage)
	if !ok || page.Freshness != agentapi.FreshnessCached || !reflect.DeepEqual(page.Sessions, want.Sessions) {
		t.Errorf("MCP cache after full list = %+v, want %+v", offline, live)
	}
}

func TestHumanSessionSnapshotReplacement(t *testing.T) {
	host := sessionCacheHost(t)
	rows := sessionCacheRows(host, "human")
	live := listMCPSessions(t, host, cacheLiveDial(host, rows[:1]))
	want, ok := live.Envelope.Data.(agentapi.SessionPage)
	if !ok || live.Envelope.Status != agentapi.StatusOK || len(want.Sessions) != 1 || !want.Sessions[0].Hibernated {
		t.Fatal(live)
	}
	assertCacheUnavailable(t, host)
	offline := listMCPSessions(t, host, cacheOffline)
	want.Freshness = agentapi.FreshnessCached
	if offline.Envelope.Status != agentapi.StatusPartial || !reflect.DeepEqual(offline.Envelope.Data, want) {
		t.Fatalf("offline human list = %+v, want %+v", offline, want)
	}
	empty := listMCPSessions(t, host, cacheLiveDial(host, nil))
	if empty.Envelope.Status != agentapi.StatusOK || !listMCPSessions(t, host, cacheOffline).IsError {
		t.Fatalf("empty observation did not clear the human snapshot: %+v", empty)
	}
}

func TestAgentLocalSessionListExcludesPipes(t *testing.T) {
	state := compactSocketTempDir(t)
	t.Setenv("MESH_STATE_DIR", state)
	t.Setenv("MESH_CONFIG_DIR", t.TempDir())
	owner, _, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	for id, purpose := range map[string]session.Purpose{"7K3D": session.PipeExecution, "8K3D": session.LineExecution, "9K3D": session.Execution} {
		dir := filepath.Join(state, "s", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ref, err := session.NewReservation(id, worker.BootID(), purpose)
		if err != nil {
			t.Fatal(err)
		}
		meta := worker.Meta{ID: id, Reservation: &ref, Command: []string{"sh"}, State: worker.StateDetached, CreatedAt: commandTestTime}
		if err := worker.WriteMeta(dir, meta); err != nil {
			t.Fatal(err)
		}
		socket, err := net.Listen("unix", paths.Socket(dir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = socket.Close() })
	}
	page, _ := sessionCacheList(t, HostRecord{ID: owner.ID}, cacheOffline, 0)
	if len(page.Sessions) != 1 || page.Sessions[0].ID != "9K3D" || page.Sessions[0].State != worker.StateDetached {
		t.Fatalf("local terminals = %+v, want only the detached PTY", page.Sessions)
	}
	stdout, stderr, err := executeCommand(t, Dependencies{}, "session", "inspect", "7K3D", "--host", owner.ID, "--json")
	assertAgentSessionFailure(t, stdout, stderr, err, agentSessionsInspect, "session.not_found", 1)
}
