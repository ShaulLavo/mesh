package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func checkCommandCopyOutput(t *testing.T, render func(*bytes.Buffer) error, path string) {
	t.Helper()
	var out bytes.Buffer
	if err := render(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{path, "Mesh updates do not maintain this copy", "brew upgrade --cask shaullavo/mesh/mesh"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output omitted %q: %s", want, &out)
		}
	}
}

func TestInstallationCheckReportsHomebrewCommandWithoutExecutingIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	brew := filepath.Join(home, "Caskroom", "mesh", "0.1.38", "mesh")
	if err := os.MkdirAll(filepath.Dir(brew), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brew, []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil { //nolint:gosec // executable fixture is never run by discovery
		t.Fatal(err)
	}
	dir := filepath.Join(home, "brew-bin")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "mesh")
	if err := os.Symlink(brew, path); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	checkCommandCopyOutput(t, func(out *bytes.Buffer) error {
		return printInstallationCommands(out, filepath.Join(home, "managed", "mesh"))
	}, path)
}
