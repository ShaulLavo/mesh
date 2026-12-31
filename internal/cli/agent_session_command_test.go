package cli

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/worker"
)

func TestAgentSessionOversizedCommand(t *testing.T) {
	for name, command := range map[string][]string{
		"1025 words": slices.Repeat([]string{"file"}, 1025),
		"5000 words": slices.Repeat([]string{"file"}, 5000),
		"70 KiB":     {"echo", strings.Repeat("x", 70<<10)},
	} {
		t.Run(name, func(t *testing.T) { checkOversizedCommand(t, command) })
	}
}

func checkOversizedCommand(t *testing.T, command []string) {
	t.Helper()
	host := sessionCacheHost(t)
	rows := sessionCacheRows(host, "build")[1:]
	rows[0].Command = command
	large, other := rows[0], rows[1]
	dial := serviceRemoteDial(host, func(req protocol.Control) protocol.Control {
		if req.Type == protocol.TypeInspect {
			return protocol.Control{Type: protocol.TypeInspected, SessionID: req.SessionID, Inspection: &protocol.SessionInspection{ObservedAt: commandTestTime}}
		}
		return protocol.Control{Type: protocol.TypeListed, Sessions: rows}
	})
	t.Run("summary", func(t *testing.T) {
		page, diagnostics := sessionCacheList(t, host, dial, 0)
		if len(diagnostics) != 0 || len(page.Sessions) != 2 || page.Sessions[1].ID != large.ID || page.Sessions[1].Command != nil || page.Sessions[1].Cwd != "" {
			t.Fatal("expected both summaries without command details")
		}
	})
	t.Run("inspect other", func(t *testing.T) {
		detail, diagnostics := inspectSessionCommand(t, host, dial, other.ID, 0)
		if len(diagnostics) != 0 || detail.Live == nil || detail.Session.ID != other.ID || !slices.Equal(detail.Session.Command, other.Command) {
			t.Fatal("missing healthy inspection")
		}
	})
	first, _ := sessionCacheList(t, host, dial, 0, "--detail", "--limit", "1")
	if first.NextPage == nil || len(first.Sessions) != 1 || first.Sessions[0].ID != other.ID || !slices.Equal(first.Sessions[0].Command, other.Command) {
		t.Fatal("wrong first page")
	}
	second, diagnostics := sessionCacheList(t, host, dial, 3, "--detail", "--page", *first.NextPage)
	checkCommandOmission(t, second.Sessions, diagnostics, large, agentSessionsList)
	detail, diagnostics := inspectSessionCommand(t, host, dial, large.ID, 3)
	checkCommandOmission(t, []agentapi.SessionSummary{detail.Session}, diagnostics, large, agentSessionsInspect)
	if detail.Live == nil {
		t.Fatal("lost live inspection")
	}
	cached, diagnostics := sessionCacheList(t, host, cacheOffline, 3, "--detail", "--page", *first.NextPage)
	if cached.Freshness != agentapi.FreshnessCached || len(diagnostics) != 2 || diagnostics[0].Code != agentapi.HostUnreachable {
		t.Fatal("missing cached page or offline diagnostic", diagnostics)
	}
	checkCommandOmission(t, cached.Sessions, diagnostics[1:], large, agentSessionsList)
	saved, diagnostics := inspectSessionCommand(t, host, cacheOffline, large.ID, 3)
	if len(diagnostics) != 2 || diagnostics[0].Code != agentapi.HostUnreachable || saved.LiveState != "unavailable" || !reflect.DeepEqual(saved.Session, detail.Session) {
		t.Fatal("cached inspection lost metadata or offline diagnostic", diagnostics)
	}
	checkCommandOmission(t, []agentapi.SessionSummary{saved.Session}, diagnostics[1:], large, agentSessionsInspect)
	assertCachedInspection(t, host, first.Sessions[0])
	cache, err := OpenCatalogCache(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.Close() }()
	stored, err := cache.Load(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range stored {
		if row.ID == large.ID && slices.Equal(row.Command, command) {
			return
		}
	}
	t.Fatal("cache lost the original launch command")
}

func inspectSessionCommand(t *testing.T, host HostRecord, dial HostDialer, id string, status int) (agentapi.SessionDetail, []agentapi.Error) {
	t.Helper()
	stdout, stderr, err := executeCommand(t, Dependencies{DialPassive: dial}, "session", "inspect", id, "--host", host.ID, "--json")
	assertCacheCommandStatus(t, stdout, stderr, err, status)
	var envelope struct {
		Data   agentapi.SessionDetail
		Errors []agentapi.Error
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Data, envelope.Errors
}

func checkCommandOmission(t *testing.T, rows []agentapi.SessionSummary, diagnostics []agentapi.Error, want protocol.SessionInfo, operation string) {
	t.Helper()
	if len(rows) != 1 || rows[0].ID != want.ID || rows[0].Command != nil || rows[0].Cwd != want.Cwd || rows[0].Label != want.Label {
		t.Fatal("expected the session without its oversized command")
	}
	if len(diagnostics) != 1 || diagnostics[0].Code != agentapi.ResourceLimit || diagnostics[0].Operation != operation || diagnostics[0].Target != want.ID || diagnostics[0].Retryable {
		t.Fatal("expected a command limit for this session only", diagnostics)
	}
}

func TestAgentLocalSessionOversizedCommand(t *testing.T) {
	setupLocalCommandTest(t)
	state := os.Getenv("MESH_STATE_DIR")
	owner, _, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	host := HostRecord{ID: owner.ID}
	row := sessionCacheRows(host, "local")[1]
	writeLocalSessionDir(t, row.ID, worker.StateDetached)
	dir := filepath.Join(state, "s", row.ID)
	meta, err := worker.ReadMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.Command, meta.Cwd, meta.Label = slices.Repeat([]string{"file"}, 5000), row.Cwd, row.Label
	if err := worker.WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	socket, err := net.Listen("unix", paths.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.Close() })
	page, _ := sessionCacheList(t, host, cacheOffline, 0)
	if len(page.Sessions) != 1 || page.Sessions[0].ID != row.ID {
		t.Fatal("missing local summary")
	}
	page, diagnostics := sessionCacheList(t, host, cacheOffline, 3, "--detail")
	checkCommandOmission(t, page.Sessions, diagnostics, row, agentSessionsList)
}

func TestAgentLocalSessionListWithExpandedMetadata(t *testing.T) {
	state := compactSocketTempDir(t)
	t.Setenv("MESH_STATE_DIR", state)
	t.Setenv("MESH_CONFIG_DIR", t.TempDir())
	owner, _, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	host := HostRecord{ID: owner.ID}
	const large, other = "7K3D", "8K3D"
	writeLocalSessionDir(t, large, worker.StateExited)
	writeLocalSessionDir(t, other, worker.StateExited)
	dir := filepath.Join(state, "s", large)
	meta, err := worker.ReadMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Each ampersand becomes six bytes in the worker's JSON record.
	meta.Command = slices.Repeat([]string{strings.Repeat("&", 64)}, 5000)
	meta.Command[0] = "/bin/echo"
	if err := worker.WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(paths.Meta(dir))
	if err != nil || info.Size() <= recovery.MaxRecordBytes {
		t.Fatalf("expected metadata larger than a checkpoint, got %v, %v", info, err)
	}
	page, _ := sessionCacheList(t, host, cacheOffline, 0)
	if len(page.Sessions) != 2 || page.Sessions[0].ID != large || page.Sessions[1].ID != other {
		t.Fatalf("local summaries = %+v", page.Sessions)
	}
	detail, _ := inspectSessionCommand(t, host, cacheOffline, other, 0)
	if detail.Session.ID != other || detail.Saved == nil {
		t.Fatalf("missing inspection of the other session: %+v", detail)
	}
}

func TestMCPSessionOversizedCommand(t *testing.T) {
	host := sessionCacheHost(t)
	row := sessionCacheRows(host, "human")[1]
	row.Command = slices.Repeat([]string{"file"}, 1025)
	live := listMCPSessions(t, host, cacheLiveDial(host, []protocol.SessionInfo{row}))
	page, ok := live.Envelope.Data.(agentapi.SessionPage)
	if !ok || live.IsError || live.Envelope.Status != agentapi.StatusPartial || page.Freshness != agentapi.FreshnessLive {
		t.Fatal("expected usable MCP session data", live.Envelope.Errors)
	}
	checkCommandOmission(t, page.Sessions, live.Envelope.Errors, row, agentSessionsList)
	cached := listMCPSessions(t, host, cacheOffline)
	diagnostics := cached.Envelope.Errors
	page.Freshness = agentapi.FreshnessCached
	if cached.IsError || cached.Envelope.Status != agentapi.StatusPartial || !reflect.DeepEqual(cached.Envelope.Data, page) || len(diagnostics) != 2 || diagnostics[0].Code != agentapi.HostUnreachable || diagnostics[1] != live.Envelope.Errors[0] {
		t.Fatal("cached MCP result lost data or diagnostics", diagnostics)
	}
}

func TestAgentSessionOversizedSavedCommand(t *testing.T) {
	host := sessionCacheHost(t)
	row := sessionCacheRows(host, "finished")[0]
	row.Command = slices.Repeat([]string{"file"}, 1025)
	dial := serviceRemoteDial(host, func(req protocol.Control) protocol.Control {
		if req.Type == protocol.TypeList {
			return protocol.Control{Type: protocol.TypeListed, Sessions: []protocol.SessionInfo{row}}
		}
		// An ended worker without a checkpoint returns its original launch record.
		fallback := recovery.Record{Version: recovery.Version, HostID: host.ID, SessionID: row.ID, Shell: "/bin/sh", ShellDirectory: row.Cwd, DirectorySource: recovery.DirectoryLaunch, Command: row.Command}
		return protocol.Control{Type: protocol.TypeInspected, SessionID: row.ID, Recovery: &fallback}
	})
	detail, diagnostics := inspectSessionCommand(t, host, dial, row.ID, 3)
	if detail.LiveState != "unavailable" || detail.Saved != nil || len(diagnostics) != 2 || diagnostics[1].Target != row.ID {
		t.Fatal("invalid fallback must affect only this session", diagnostics)
	}
	checkCommandOmission(t, []agentapi.SessionSummary{detail.Session}, diagnostics[:1], row, agentSessionsInspect)
}
