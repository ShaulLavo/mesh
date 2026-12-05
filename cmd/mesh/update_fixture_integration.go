//go:build mesh_integration

package main

import (
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/shaul/mesh/internal/paths"
)

var signedFixture string

func updateFixture(args []string) bool {
	fault := os.Getenv("MESH_TEST_SUCCESSOR_FAULT")
	if signedFixture != "successor" || fault == "" || len(args) == 0 || args[0] != "daemon" {
		return false
	}
	state, err := paths.StateDirPath()
	if err != nil {
		panic(err)
	}
	switch fault {
	case "bind":
		for i, arg := range args {
			if strings.HasPrefix(arg, "--tailnet-port=") {
				args[i] = "--tailnet-port=" + os.Getenv("MESH_TEST_BUSY_PORT")
			}
		}
	case "missing-ssh":
		// Discovered addresses still drive the real control listener. Expose
		// an additional IPv6 loopback address to disable configured SSH.
		_ = os.Setenv("MESH_FAKE_TAILSCALE_STATUS", filepath.Join(state, "without-ssh.json"))
	case "hang", "clean-exit", "hard-hang":
		waitFixtureTermination(state, fault == "hard-hang")
		return true
	case "exit":
		os.Exit(42)
	}
	return false
}

func waitFixtureTermination(state string, hard bool) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := os.WriteFile(filepath.Join(state, "fixture-started"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		panic(err)
	}
	if !hard {
		<-signals
		return
	}
	for range signals {
		if err := os.WriteFile(filepath.Join(state, "fixture-ignored-term"), []byte("ignored"), 0600); err != nil {
			panic(err)
		}
	}
}
