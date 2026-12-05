package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestVersionMetadataPreservesRetainedConfigurationDuringBridge(t *testing.T) {
	path := writeClientConfigFixture(t, obsoleteConfigFixture())
	state := t.TempDir()
	t.Setenv("MESH_STATE_DIR", state)
	for _, flag := range []string{"--json", "--licenses"} {
		if _, _, err := executeCommand(t, Dependencies{}, "version", flag); err != nil {
			t.Fatal(err)
		}
		if after, err := readClientConfigTestFile(path); err != nil || !bytes.Equal(after, obsoleteConfigFixture()) {
			t.Fatalf("metadata changed retained client configuration: %v", err)
		}
	}
}

func TestVersionMetadataDoesNotCreateOrRetireState(t *testing.T) {
	path := writeClientConfigFixture(t, obsoleteConfigFixture())
	state := filepath.Join(t.TempDir(), "absent-state")
	t.Setenv("MESH_STATE_DIR", state)
	if _, _, err := executeCommand(t, Dependencies{}, "version", "--json"); err != nil {
		t.Fatal(err)
	}
	after, err := readClientConfigTestFile(path)
	if err != nil || !bytes.Equal(after, obsoleteConfigFixture()) {
		t.Fatal("metadata probe retired client state")
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("metadata probe created workload state: %v", err)
	}
}

func TestVersionMetadataPreservesInvalidClientConfig(t *testing.T) {
	contents := []byte(`{"version":1,"hosts":[],"unexpected":true}`)
	path := writeClientConfigFixture(t, contents)
	state := t.TempDir()
	t.Setenv("MESH_STATE_DIR", state)
	if _, _, err := executeCommand(t, Dependencies{}, "version", "--json"); err != nil {
		t.Fatalf("metadata probe read client configuration: %v", err)
	}
	after, err := readClientConfigTestFile(path)
	if err != nil || !bytes.Equal(after, contents) {
		t.Fatal("failed validation changed configuration")
	}
}
