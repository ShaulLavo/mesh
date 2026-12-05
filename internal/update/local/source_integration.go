//go:build mesh_integration

package local

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func configureFixtureSource(u *Updater) {
	base, err := url.Parse(os.Getenv("MESH_TEST_SIGNED_UPDATE_SERVER"))
	if err != nil || base.Scheme != "http" || base.User != nil || base.Port() == "" {
		return
	}
	ip := net.ParseIP(base.Hostname())
	if ip == nil || !ip.IsLoopback() || base.Path != "" || base.RawQuery != "" || base.Fragment != "" {
		return
	}
	prefix := strings.TrimSuffix(base.String(), "/")
	u.latestURL, u.assetBase = prefix+"/latest", prefix+"/download/"
}

func configureFixtureTiming(t *trialTiming) {
	if os.Getenv("MESH_TEST_UPDATE_TRIAL") == "" {
		return
	}
	t.deadline, t.restore, t.soak, t.sample = 25*time.Second, 25*time.Second, 2*time.Second, 100*time.Millisecond
	if os.Getenv("MESH_TEST_SUCCESSOR_FAULT") == "hard-hang" {
		t.restore = 60 * time.Second
	}
}

func configureFixtureService(unit, target *string) {
	name := os.Getenv("MESH_TEST_UPDATE_TRIAL")
	if !strings.HasPrefix(name, "mesh-signed-proof-") || strings.ContainsAny(name, "/\\") {
		return
	}
	*unit, *target = name+".service", name
}

func fixtureWatchPoint(state, point string) time.Duration {
	marker := filepath.Join(state, "update", "pause-"+point)
	if _, err := os.Stat(marker); err != nil {
		return 0
	}
	start := time.Now()
	if err := unix.Kill(os.Getpid(), unix.SIGSTOP); err != nil {
		return 0
	}
	return time.Since(start)
}
