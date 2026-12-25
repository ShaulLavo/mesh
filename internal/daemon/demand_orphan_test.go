package daemon

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/worker"
)

func ageSessionDirectory(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverySkipsAbandonedDirectoriesWithoutRemovingThem(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	for _, id := range []string{"7CMQ", "J1HM"} {
		dir := filepath.Join(l.sessionsDir, id)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ageSessionDirectory(t, dir)
	}
	logDir := filepath.Join(l.sessionsDir, "J1HM")
	if err := os.WriteFile(paths.Log(logDir), []byte("failed to start"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageSessionDirectory(t, logDir)
	if _, found, err := l.findLabelled(t.Context(), "serve /dev"); err != nil || found {
		t.Fatalf("abandoned directories blocked discovery: found=%t err=%v", found, err)
	}
	if _, err := os.Stat(paths.Log(logDir)); err != nil {
		t.Fatalf("discovery removed failed launch diagnostics: %v", err)
	}
	ref, err := worker.Reserve(l.sessionsDir, session.Managed)
	if err != nil {
		t.Fatal(err)
	}
	meta := worker.Meta{ID: ref.ID, Label: "serve /dev", State: worker.StateRunning, Reservation: &ref}
	if err := worker.WriteMeta(filepath.Join(l.sessionsDir, ref.ID), meta); err != nil {
		t.Fatal(err)
	}
	candidate, found, err := l.findLabelled(t.Context(), meta.Label)
	if err != nil || !found || candidate.ID != ref.ID {
		t.Fatalf("lost running service: %+v, %v", candidate, err)
	}
}

func requireDiscoveryBlocked(t *testing.T, l *lifecycle) {
	t.Helper()
	if _, found, err := l.findLabelled(t.Context(), "serve /dev"); err == nil || found {
		t.Fatalf("uncertain worker allowed another launch: found=%t err=%v", found, err)
	}
}

func TestDiscoveryBlocksBeforeReservationAndWithLiveSocket(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	dir := filepath.Join(l.sessionsDir, "7CMQ")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Reserve creates the directory before publishing the first marker.
	requireDiscoveryBlocked(t, l)
	listener, err := net.Listen("unix", paths.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ageSessionDirectory(t, dir)
	requireDiscoveryBlocked(t, l)
}

func TestDiscoveryBlocksDamagedAndIncompleteSessions(t *testing.T) {
	for _, path := range []func(string) string{paths.Meta, paths.Launching, paths.Owner} {
		l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
		dir := filepath.Join(l.sessionsDir, "7CMQ")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(dir), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		ageSessionDirectory(t, dir)
		requireDiscoveryBlocked(t, l)
	}
}

func TestDiscoveryBlocksUnpublishedKeyedJob(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	ref, err := worker.Reserve(l.sessionsDir, session.Execution)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(l.sessionsDir, ref.ID)
	ageSessionDirectory(t, dir)
	requireDiscoveryBlocked(t, l)
}

func TestDiscoveryRequiresMatchingReservationFromAnotherBoot(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	ref, err := worker.ReservePreferring(l.sessionsDir, session.Managed, "J1HM")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(l.sessionsDir, ref.ID)
	ref.BootID = "previous-boot"
	write := func(r session.Reservation) {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".reservation"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(ref)
	if _, found, err := l.findLabelled(t.Context(), "serve /dev"); err != nil || found {
		t.Fatalf("prior boot blocked discovery: found=%t err=%v", found, err)
	}
	ref.ID = "7CMQ"
	write(ref)
	requireDiscoveryBlocked(t, l)
}

func TestDiscoveryRejectsLinkedSessionDirectory(t *testing.T) {
	l := labelledTestLifecycle(t, &lifecycleTestCatalog{}, nil)
	target := filepath.Join(l.sessionsDir, "empty")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	ageSessionDirectory(t, target)
	if err := os.Symlink("empty", filepath.Join(l.sessionsDir, "7CMQ")); err != nil {
		t.Fatal(err)
	}
	requireDiscoveryBlocked(t, l)
}
