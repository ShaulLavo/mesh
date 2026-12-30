// Package install embeds the remote installers and canonical service assets.
package install

import (
	_ "embed"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const (
	SystemdUnit  = "mesh.service"
	LaunchdLabel = "dev.shaulavo.mesh"
)

var (
	//go:embed linux.sh
	linux string
	//go:embed darwin.sh
	darwin string
	//go:embed login.sh
	guiLogin string
	//go:embed assets/launchd.sh
	launchdActivation string
	//go:embed assets/mesh.service
	systemdService string
	//go:embed assets/dev.shaulavo.mesh.plist
	launchdService string
)

// ServiceOptions provides the configurable values in a service asset.
type ServiceOptions struct {
	DaemonPort    uint16
	SSHPort       uint16
	WebSocketPath string
}

// Script returns the installer for a Go operating-system name.
func Script(goos string) (string, bool) {
	switch goos {
	case "linux":
		return linux, true
	case "darwin":
		return guiLogin + launchdActivation + darwin, true
	default:
		return "", false
	}
}

const loginProblemPrefix = "MESH_LOGIN_PROBLEM="

// LoginCheck returns the script for /bin/sh that finds out whether a Mac can run
// Mesh for this user. LoginProblem reads its output. Run it before the first step
// that changes the Mac.
func LoginCheck() string {
	return guiLogin + "if gui_login_missing; then printf '" + loginProblemPrefix + "%s\\n' \"$login_problem\"; fi\n"
}

// LoginProblem returns why Mesh cannot run, or "" when LoginCheck found no
// problem or got no clear answer.
func LoginProblem(output []byte) string {
	for line := range strings.Lines(string(output)) {
		if problem, found := strings.CutPrefix(line, loginProblemPrefix); found {
			return strings.TrimSpace(problem)
		}
	}
	return ""
}

// Command returns the command that runs an installer script for a Go
// operating-system name.
//
// The macOS installer runs its launchd step as a job with job control. Its
// /bin/sh can be dash, which has none without a terminal, but bash is always
// there. The shell gets the whole script as an argument, because bash repeats
// lines after such a job when it reads the script from a file.
func Command(goos, script string, args ...string) []string {
	shell := []string{"/bin/sh"}
	if goos == "darwin" {
		shell = []string{"/bin/bash", "--posix"}
	}
	return slices.Concat(shell, []string{"-c", script, "mesh-installer"}, args)
}

func serviceAsset(goos string) (string, bool) {
	switch goos {
	case "linux":
		return systemdService, true
	case "darwin":
		return launchdService, true
	default:
		return "", false
	}
}

// RenderService renders the canonical service asset for one remote install.
func RenderService(goos string, opts ServiceOptions) (string, error) {
	asset, ok := serviceAsset(goos)
	if !ok {
		return "", fmt.Errorf("unsupported service operating system %q", goos)
	}
	if opts.DaemonPort == 0 {
		return "", fmt.Errorf("service port must be positive")
	}
	if opts.SSHPort == 0 {
		return "", fmt.Errorf("service SSH port must be positive")
	}
	if opts.WebSocketPath == "" || opts.WebSocketPath[0] != '/' {
		return "", fmt.Errorf("service WebSocket path must be absolute")
	}
	for _, r := range opts.WebSocketPath {
		if !(r == '/' || r == '-' || r == '_' || r == '.' || r == '~' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return "", fmt.Errorf("service WebSocket path contains unsupported character %q", r)
		}
	}
	binaryPath := "%h/.local/bin/mesh"
	standardOut := ""
	standardErr := ""
	if goos == "darwin" {
		binaryPath = "${HOME}/.local/bin/mesh"
		standardOut = "${HOME}/.local/state/mesh/daemon.log"
		standardErr = "${HOME}/.local/state/mesh/daemon.err.log"
	}
	asset = strings.NewReplacer(
		"@MESH_BINARY@", binaryPath,
		"@MESH_BINARY_DIR@", strings.TrimSuffix(binaryPath, "/mesh"),
		"@MESH_PORT@", strconv.Itoa(int(opts.DaemonPort)),
		"@MESH_SSH_PORT@", strconv.Itoa(int(opts.SSHPort)),
		"@MESH_WEBSOCKET_PATH@", opts.WebSocketPath,
		"@MESH_STDOUT@", standardOut,
		"@MESH_STDERR@", standardErr,
	).Replace(asset)
	if strings.Contains(asset, "@MESH_") {
		return "", fmt.Errorf("service asset for %s contains an unresolved token", goos)
	}
	return asset, nil
}
