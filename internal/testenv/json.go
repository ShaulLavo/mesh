package testenv

import (
	"encoding/json"
	"os"
	"testing"
)

// SeedJSON writes fixture data before any reader starts.
func SeedJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode fixture %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("seed fixture %s: %v", path, err)
	}
}
