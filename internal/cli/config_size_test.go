package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/hostprofile"
	"github.com/shaul/mesh/internal/identity"
)

func TestConfigSizeHookInstallAndUninstall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	settings := `{"items":[` + strings.Repeat("0,", 2048) + `0],"keep":"` + strings.Repeat("x", maximumAgentSettingsBytes-8192) + `"}`
	if err := os.WriteFile(path, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"--install", "--uninstall"} {
		if _, _, err := executeCommand(t, Dependencies{}, "agent", "setup", "claude", action, "--path", path); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		data, err := readAgentSettings(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(`"hooks"`)) != (action == "--install") {
			t.Fatalf("unexpected hooks after %s", action)
		}
	}
	assertConfigBytes(t, path, []byte(settings+"\n"))
}

func TestConfigSizeHookOverflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	before := []byte(`{"keep":"` + strings.Repeat("x", maximumAgentSettingsBytes-11) + `"}`)
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := executeCommand(t, Dependencies{}, "agent", "setup", "claude", "--install", "--path", path)
	if err == nil {
		t.Error("installed hooks beyond the settings limit")
	}
	assertConfigBytes(t, path, before)
}

func TestConfigSizeSaveHost(t *testing.T) {
	before := []byte(`{"version":1,"hosts":[]}`)
	path := writeClientConfigFixture(t, before)
	record := HostRecord{ID: "host", Endpoint: "ws://100.64.0.2:7777/mesh"}
	empty, err := json.Marshal(hostConfig{Version: hostConfigVersion, Hosts: []HostRecord{record}})
	if err != nil {
		t.Fatal(err)
	}
	record.MeshIdentity = strings.Repeat("x", clientConfigLimit-len(empty)-1)
	if err := SaveHost(record); err != nil {
		t.Fatal(err)
	}
	if err := retireClientAliases(t.Context()); err != nil {
		t.Fatal(err)
	}
	saved, err := readClientConfigTestFile(path)
	if err != nil || len(saved) != clientConfigLimit || saved[len(saved)-1] != '\n' {
		t.Fatalf("saved %d bytes, want exactly %d including newline: %v", len(saved), clientConfigLimit, err)
	}
	record.MeshIdentity += "x"
	if err := SaveHost(record); err == nil {
		t.Error("saved host beyond the config limit")
	}
	assertConfigBytes(t, path, saved)
}

func TestConfigSizeAliasRetirement(t *testing.T) {
	fixture := obsoleteConfigFixture()
	before := bytes.Replace(fixture, []byte("pin"), bytes.Repeat([]byte("x"), clientConfigLimit-len(fixture)), 1)
	writeClientConfigFixture(t, before)
	if err := retireClientAliases(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := retireClientAliases(t.Context()); err != nil {
		t.Fatalf("reactivate host config: %v", err)
	}
	config, err := loadHostConfig()
	if err != nil || len(config.Hosts) != 1 || len(config.Hosts[0].MeshIdentity) != clientConfigLimit-len(fixture) {
		t.Fatalf("retired config lost the host: %v", err)
	}
}

func TestConfigSizeAliasOverflow(t *testing.T) {
	before := bytes.Replace(obsoleteConfigFixture(), []byte("pin"), bytes.Repeat([]byte("&"), clientConfigLimit/6), 1)
	path := writeClientConfigFixture(t, before)
	if err := retireClientAliases(t.Context()); err == nil {
		t.Error("retired aliases beyond the config limit after JSON escaping")
	}
	assertConfigBytes(t, path, before)
}

func assertConfigBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := readClientConfigTestFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("unexpected configuration (%d bytes, want %d): %v", len(got), len(want), err)
	}
}

func TestConfigSizeUnchangedProfileEdit(t *testing.T) {
	state, config := privateConfigFixtureDir(t), privateConfigFixtureDir(t)
	t.Setenv("MESH_STATE_DIR", state)
	t.Setenv("MESH_CONFIG_DIR", config)
	t.Setenv("VISUAL", "true")
	host, _, err := identity.LoadOrCreate(state)
	if err != nil {
		t.Fatal(err)
	}
	profile := hostprofile.Editable{SchemaVersion: hostprofile.SchemaVersion, Instructions: strings.Repeat("&", 5300), Labels: map[string]string{}}
	for i := range hostprofile.HostLimits.Labels {
		profile.Labels[fmt.Sprintf("key%d", i)] = "abcdefghijkl"
	}
	store := hostprofile.OpenHostStore(config, host.ID)
	first, _, err := store.Set(t.Context(), 0, profile)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeCommand(t, Dependencies{}, "profile", "edit"); err != nil {
		t.Fatal(err)
	}
	after, err := store.Read()
	if err != nil || after.Value == nil || after.Value.Revision != first.Revision+1 || after.Value.Instructions != profile.Instructions {
		t.Fatalf("unchanged edit did not save the profile: %v", err)
	}
}
