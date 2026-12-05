//go:build mesh_integration

package local

import (
	"errors"
	"fmt"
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

func fixtureWatchPoint(state, point string) {
	marker := filepath.Join(state, "update", "pause-"+point)
	if _, err := os.Stat(marker); err != nil {
		return
	}
	_ = unix.Kill(os.Getpid(), unix.SIGSTOP)
}

func fixtureTrialHealthPoint(state string, record *trialRecord) error {
	request := filepath.Join(state, "update", "pause-trial-health")
	waiting := request + ".waiting"
	start := time.Now()
	if err := os.Rename(request, waiting); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("acknowledge fixture health pause: %w", err)
	}
	if err := waitForFixtureHealthResume(waiting); err != nil {
		return err
	}
	// The controller, not the daemon under test, owns this delay.
	record.Deadline = record.Deadline.Add(time.Since(start))
	return writeTrial(state, *record)
}

func waitForFixtureHealthResume(waiting string) error {
	limit := time.Now().Add(2 * time.Minute)
	for time.Now().Before(limit) {
		_, err := os.Stat(waiting)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("wait for fixture health resume: %w", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("fixture did not release the watcher health pause")
}
