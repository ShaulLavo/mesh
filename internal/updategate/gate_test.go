package updategate

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestGateTracksLegacyHelperPublication(t *testing.T) {
	dir := t.TempDir()
	if err := Check(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Dir(Path(dir)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(dir), []byte("fixture-bridge\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var blocked *UpdatingError
	if err := Check(dir); !errors.As(err, &blocked) || blocked.Operation != "fixture-bridge" {
		t.Fatalf("gate = %v", err)
	}
	if err := os.Remove(Path(dir)); err != nil {
		t.Fatal(err)
	}
	if err := Check(dir); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableGateFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(Path(dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := Check(dir); err == nil {
		t.Fatal("invalid gate allowed launch")
	}
}
