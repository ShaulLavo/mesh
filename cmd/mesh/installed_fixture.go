//go:build mesh_installed_fixture

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/transporttrace"
)

// Unpublished installed fixtures can fail a real native daemon start.
func init() {
	path := os.Getenv("MESH_INSTALLED_FAULT")
	if path == "" || len(os.Args) < 2 || os.Args[1] != "daemon" {
		return
	}
	var fault struct {
		Daemon []string `json:"daemon"`
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &fault) != nil {
		os.Exit(71)
	}
	recordInstalledStart()
	if slices.Contains(fault.Daemon, release.Version) {
		os.Exit(70)
	}
	configureTransportLifecycle()
}

func configureTransportLifecycle() {
	directory := os.Getenv("MESH_TRANSPORT_LIFECYCLE_DIR")
	if directory == "" {
		return
	}
	build := release.Current()
	transporttrace.Configure(transporttrace.New(directory, transporttrace.Identity{
		PID: os.Getpid(), Version: build.Version, Commit: build.Commit, Digest: build.Digest,
	}))
}

func recordInstalledStart() {
	path := os.Getenv("MESH_INSTALLED_START_RECORD")
	if path == "" {
		return
	}
	entry := map[string]any{"version": release.Version, "pid": os.Getpid()}
	data, err := json.Marshal(entry)
	if err != nil {
		os.Exit(73)
	}
	if err := writeInstalledMarker(path+"."+release.Version+".json", data); err != nil {
		os.Exit(73)
	}
}

func writeInstalledMarker(path string, value []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".installed-start-*")
	if err != nil {
		return fmt.Errorf("create installed startup marker: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, writeErr := file.Write(value)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("write installed startup marker: %w", err)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace installed startup marker: %w", err)
	}
	return nil
}
