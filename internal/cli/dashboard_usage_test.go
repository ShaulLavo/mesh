package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/testenv"
	"github.com/shaul/mesh/internal/transport"
)

const testUsageCollector = "khI9qfAZ1eqQXe4C2JhMIfS8lwSL_GC5Aef-MsKEYZE"

func usageCollectorFixture() HostRecord {
	return HostRecord{ID: testUsageCollector, MeshIdentity: testUsageCollector, Endpoint: "ws://100.64.0.2:7777/mesh"}
}

func TestUsageConfigRoundTrip(t *testing.T) {
	path := writeClientConfigFixture(t, []byte(`{"version":1,"hosts":[],"dashboard":{"theme":"rose-pine"},"usageCollector":"`+testUsageCollector+`"}`))
	if err := SaveHost(usageCollectorFixture()); err != nil {
		t.Fatal(err)
	}
	config, err := loadHostConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.Dashboard == nil || config.Dashboard.Theme != "rose-pine" || config.UsageCollector != testUsageCollector || len(config.Hosts) != 1 || config.Hosts[0].ID != testUsageCollector {
		t.Fatalf("host write changed the selected collector or theme: %+v", config)
	}
	raw, err := readClientConfigTestFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "usageFeedURL") {
		t.Fatal("host write restored the retired URL")
	}
}

func TestUsageConfigRejectsRetiredFieldAndNonIdentity(t *testing.T) {
	for _, document := range []string{
		`{"version":1,"hosts":[],"dashboard":{"usageFeedURL":""}}`,
		`{"version":1,"hosts":[],"dashboard":{"usageFeedURL":"https://fixture.invalid/usage"}}`,
		`{"version":1,"hosts":[],"usageCollector":"pc"}`,
	} {
		if _, err := parseHostConfig([]byte(document), "hosts.json"); err == nil {
			t.Fatalf("invalid usage configuration accepted: %s", document)
		}
	}
}

func TestUsageSelectsOnlyLocalOrPinnedAdoptedCollector(t *testing.T) {
	state := t.TempDir()
	t.Setenv("MESH_STATE_DIR", state)
	owner, _, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	config := hostConfig{Hosts: []HostRecord{usageCollectorFixture()}}
	for _, selected := range []string{"", owner.ID, testUsageCollector} {
		config.UsageCollector = selected
		target, err := usageCollector(config)
		if err != nil {
			t.Fatal(err)
		}
		want := owner.ID
		if selected == testUsageCollector {
			want = testUsageCollector
		}
		if target.ID != want || target.MeshIdentity != want || target.local != (want == owner.ID) {
			t.Fatalf("selector %q resolved to %+v", selected, target)
		}
	}
	config.Hosts[0].MeshIdentity = owner.ID
	if _, err := usageCollector(config); err == nil {
		t.Fatal("mismatched adoption pin was accepted")
	}
	config.Hosts = nil
	if _, err := usageCollector(config); err == nil {
		t.Fatal("unadopted collector was accepted")
	}
}

func usageReplyFixture(id string, sourceStatus string) *protocol.UsageReport {
	return &protocol.UsageReport{
		SchemaVersion: 1, CollectorID: id, GeneratedAt: time.Now().UTC(),
		Sources:  []protocol.UsageSource{{ID: "codex-native", Provider: "codex", Status: sourceStatus}},
		Accounts: []protocol.UsageAccount{},
	}
}

func TestUsageCommandUsesPassiveCollectorControl(t *testing.T) {
	report := usageReplyFixture(testUsageCollector, "available")
	socket, done := startDaemonCreateServer(t, func(conn transport.Conn, request protocol.Control) error {
		if request.Type != protocol.TypeUsageRead || request.RequestID == "" || request.Usage != nil {
			return fmt.Errorf("unexpected usage control: %+v", request)
		}
		return writeDaemonControl(conn, protocol.Control{Type: protocol.TypeUsageResult, RequestID: request.RequestID, Usage: report})
	})
	t.Setenv("MESH_STATE_DIR", filepath.Dir(socket))
	if _, _, err := identity.LoadOrCreate(filepath.Dir(socket)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MESH_CONFIG_DIR", t.TempDir())
	if err := writeHostConfig(hostConfig{Version: 1, UsageCollector: testUsageCollector, Hosts: []HostRecord{usageCollectorFixture()}}); err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, host HostRecord) (transport.Conn, error) {
		if host.MeshIdentity != testUsageCollector || host.local {
			return nil, fmt.Errorf("unexpected usage destination: %+v", host)
		}
		return dialAgentLocal(ctx, socket)
	}
	stdout, stderr, err := executeCommand(t, Dependencies{DialPassive: dial}, "usage", "--json")
	if err != nil || stderr != "" {
		t.Fatalf("usage command: stderr=%q err=%v", stderr, err)
	}
	var got protocol.UsageReport
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatal(err)
	}
	if got.CollectorID != report.CollectorID || len(got.Sources) != 1 || got.Sources[0] != report.Sources[0] {
		t.Fatalf("usage output changed the collector report: %+v", got)
	}
	awaitDaemonServer(t, done)
}

func TestUsageRejectsReportFromUnexpectedIdentity(t *testing.T) {
	socket, done := startDaemonCreateServer(t, func(conn transport.Conn, request protocol.Control) error {
		reply := usageReplyFixture("different-owner", "available")
		return writeDaemonControl(conn, protocol.Control{Type: protocol.TypeUsageResult, RequestID: request.RequestID, Usage: reply})
	})
	dial := func(ctx context.Context, _ HostRecord) (transport.Conn, error) {
		return dialAgentLocal(ctx, socket)
	}
	if _, err := readCollectorUsage(t.Context(), dial, usageCollectorFixture()); err == nil || !strings.Contains(err.Error(), "another Mesh identity") {
		t.Fatalf("unexpected collector reply was accepted: %v", err)
	}
	awaitDaemonServer(t, done)
}

func TestDashboardUsageReadbackShowsSettledCollectorResult(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testenv.HangTimeout)
	defer cancel()
	calls := 0
	due := time.Now().Add(time.Hour).UTC()
	read := func(context.Context) (*protocol.UsageReport, error) {
		calls++
		report := usageReplyFixture(testUsageCollector, "collecting")
		report.Sources[0].NextAttemptAt = &due
		if calls == 2 {
			report.Sources[0].Status = "available"
		}
		return report, nil
	}
	var statuses []string
	watchCollectorUsage(ctx, read, func(update DashboardUsageUpdate) {
		statuses = append(statuses, update.Report.Sources[0].Status)
		if len(statuses) == 2 {
			cancel()
		}
	})
	if strings.Join(statuses, ",") != "collecting,available" || calls != 2 {
		t.Fatalf("warm refresh did not settle: statuses=%v reads=%d", statuses, calls)
	}
}

func TestUsageCommandDoesNotInitializeLocalState(t *testing.T) {
	state := filepath.Join(t.TempDir(), "absent")
	t.Setenv("MESH_STATE_DIR", state)
	t.Setenv("MESH_CONFIG_DIR", t.TempDir())
	_, _, err := executeCommand(t, Dependencies{}, "usage", "--json")
	if err == nil {
		t.Fatal("uninitialized usage collector was accepted")
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("usage initialized local state: %v", err)
	}
}
