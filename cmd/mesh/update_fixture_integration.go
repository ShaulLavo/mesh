//go:build mesh_integration

package main

import (
	"context"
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
	case "hang", "clean-exit":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer stop()
		if err := os.WriteFile(filepath.Join(state, "fixture-started"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			panic(err)
		}
		<-ctx.Done()
		return true
	case "exit":
		os.Exit(42)
	}
	return false
}
