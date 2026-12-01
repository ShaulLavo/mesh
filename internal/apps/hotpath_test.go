package apps

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/storage"
)

func TestAdmissionActivityWriteBudgetAndRestartSlack(t *testing.T) {
	f := newUnifiedFixture(t)
	app := f.createStatic(t, map[string]string{"index.html": "ok"})

	var writes atomic.Int64
	f.store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
		writes.Add(1)
		return tx.Commit()
	})
	defer f.store.SetAppCommitHookForTest(nil)

	rt := f.holder.RuntimeForTest()
	for range 50 {
		f.advance(time.Second)
		_, _, _, release, err := rt.admit(httptest.NewRequest(http.MethodGet, URL(app.ID)+"/", nil), app.ID)
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if writes.Load() > 1 {
		t.Fatalf("50 admissions within 1 minute did %d SQLite writes, want <= 1", writes.Load())
	}

	for range 129 {
		f.advance(time.Second)
		_, _, _, release, err := rt.admit(httptest.NewRequest(http.MethodGet, URL(app.ID)+"/", nil), app.ID)
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if writes.Load() > 3 {
		t.Fatalf("179 one-second admissions did %d SQLite writes, want <= 3", writes.Load())
	}
	liveSnap := rt.entryFor(app.ID).snapshot.Load()
	f.restart(t)
	reloaded := f.holder.RuntimeForTest().entryFor(app.ID).snapshot.Load()
	lag := liveSnap.record.ExpiresAt.Sub(reloaded.record.ExpiresAt)
	if lag < 0 || lag > time.Minute {
		t.Fatalf("restart lost %s of activity (want <= 1m)", lag)
	}
}

func TestWebSocketAdmissionWithoutDataDoesNotWrite(t *testing.T) {
	f := newUnifiedFixture(t)
	app := f.createStatic(t, map[string]string{"index.html": "ok"})
	var writes atomic.Int64
	f.store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
		writes.Add(1)
		return tx.Commit()
	})
	defer f.store.SetAppCommitHookForTest(nil)

	f.advance(2 * time.Minute)
	req := httptest.NewRequest(http.MethodGet, URL(app.ID)+"/", nil)
	req.Header.Set("Upgrade", "websocket")
	_, _, _, release, err := f.holder.RuntimeForTest().admit(req, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if writes.Load() != 0 {
		t.Fatalf("idle websocket admission writes = %d, want 0", writes.Load())
	}
}

func TestWarmAdmissionDoesNotTakeOwnerGate(t *testing.T) {
	f := newUnifiedFixture(t)
	app := f.createStatic(t, map[string]string{"index.html": "ok"})
	rt := f.holder.RuntimeForTest()
	rt.ownerGate.Lock()
	defer rt.ownerGate.Unlock()

	done := make(chan error, 1)
	go func() {
		_, _, _, release, err := rt.admit(httptest.NewRequest(http.MethodGet, URL(app.ID)+"/", nil), app.ID)
		if release != nil {
			release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("warm admission blocked on ownerGate")
	}
}

func TestUpstreamPoolDropsStaleSocketIdentity(t *testing.T) {
	pool := newUpstreamPool()
	defer pool.closeAll()
	addr := netip.MustParseAddrPort("127.0.0.1:18081")
	first := pool.forListener(sockdiag.AttributedListener{Address: addr, Identity: 101})
	again := pool.forListener(sockdiag.AttributedListener{Address: addr, Identity: 101})
	if first != again {
		t.Fatal("transport was not reused for identical verified listener")
	}
	replaced := pool.forListener(sockdiag.AttributedListener{Address: addr, Identity: 202})
	if replaced == first {
		t.Fatal("transport was reused across changed socket identity")
	}
}

func BenchmarkAppAdmission(b *testing.B) {
	for _, tombstones := range []int{0, 1000, 16000} {
		b.Run(fmt.Sprintf("tombstones=%d", tombstones), func(b *testing.B) {
			benchmarkAppAdmission(b, tombstones)
		})
	}
}

func benchmarkAppAdmission(b *testing.B, tombstones int) {
	store, err := storage.Open(context.Background(), filepath.Join(b.TempDir(), "mesh.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC()
	holder, err := NewHolder(context.Background(), HolderConfig{
		Store:    store,
		Key:      key,
		DataRoot: filepath.Join(b.TempDir(), "apps-data"),
		Now:      func() time.Time { return now },
	})
	if err != nil {
		b.Fatal(err)
	}
	ownerID := holder.OwnerID()
	holder.Close()

	// Seed tombstones into permanent label/hostname history tables plus 1 active app.
	err = store.WithAppWriteTx(context.Background(), storage.AppWriteOptions{}, func(tx *sql.Tx) error {
		labelStmt, err := tx.Prepare("INSERT INTO app_registry_labels (label, owner_id, final_status) VALUES (?, ?, 'deleted')")
		if err != nil {
			return fmt.Errorf("prepare tombstone insert: %w", err)
		}
		defer func() { _ = labelStmt.Close() }()
		for n := range tombstones {
			label := benchLabel(n)
			if _, err := labelStmt.Exec(label, ownerID); err != nil {
				return fmt.Errorf("insert tombstone %s: %w", label, err)
			}
		}
		return storage.AllocateAppTx(context.Background(), tx, storage.AppRow{
			Label:         "7k3d",
			OwnerID:       ownerID,
			Kind:          kindStatic,
			Status:        statusActive,
			Ready:         true,
			Revision:      "rev1",
			Generation:    1,
			ExpiresAt:     now.Add(IdleTTL),
			WorkspaceJSON: encodeWorkspace(workspaceState{Phase: phaseReady}),
		}, []string{"7k3d.apps.test"}, nil, nil)
	})
	if err != nil {
		b.Fatal(err)
	}

	holder, err = NewHolder(context.Background(), HolderConfig{
		Store:    store,
		Key:      key,
		DataRoot: filepath.Join(b.TempDir(), "apps-data"),
		Now:      func() time.Time { return now },
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(holder.Close)

	var writes atomic.Int64
	store.SetAppCommitHookForTest(func(_ context.Context, tx *sql.Tx) error {
		writes.Add(1)
		return tx.Commit()
	})
	b.Cleanup(func() { store.SetAppCommitHookForTest(nil) })

	rt := holder.RuntimeForTest()
	req := httptest.NewRequest(http.MethodGet, URL("7k3d"), nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _, _, release, err := rt.admit(req, "7k3d")
		if err != nil {
			b.Fatal(err)
		}
		release()
	}
	b.ReportMetric(float64(writes.Load())/float64(b.N), "writes/op")
}

func benchLabel(n int) string {
	const alpha = crockfordAlphabet
	v := n + 100
	var b [4]byte
	for i := 3; i >= 0; i-- {
		b[i] = alpha[v%len(alpha)]
		v /= len(alpha)
	}
	s := string(b[:])
	if s == "7k3d" || s == managementLabel {
		return "zzzz"
	}
	return s
}
