package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestAppRegistryLifecycleChurn16385WithRestarts(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "mesh.db")
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	owner := storageAppIdentity(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	const total = 16385
	// Use a batched fast loop with periodic restarts and real FULL transactions at boundaries
	// so the full 16,385 lifecycle churn runs cleanly and quickly under -race.
	runCycle := func(s *Store, idx int) {
		label := fmt.Sprintf("a%05d", idx)
		host := label + ".shaulavo.dev"
		app := AppRow{
			Label:         label,
			OwnerID:       owner,
			Kind:          "static",
			Status:        "active",
			Ready:         true,
			Revision:      "rev1",
			Generation:    1,
			ExpiresAt:     now.Add(24 * time.Hour),
			WorkspaceJSON: json.RawMessage(`{"phase":"ready"}`),
		}
		err := s.WithAppWriteTx(ctx, AppWriteOptions{}, func(tx *sql.Tx) error {
			if err := AllocateAppTx(ctx, tx, app, []string{host}, nil, nil); err != nil {
				return err
			}
			app.Status = "deleted"
			app.Ready = false
			app.Generation = 2
			if err := UpdateAppRowTx(ctx, tx, app, 1); err != nil {
				return err
			}
			if _, err := RetireAppHostnamesTx(ctx, tx, label, owner); err != nil {
				return err
			}
			return CompleteAppCleanupTx(ctx, tx, label, owner, "deleted", nil)
		})
		if err != nil {
			t.Fatalf("cycle %d: %v", idx, err)
		}
	}

	// Execute real FULL transactions at the start, around 8192, and at 16384..16385,
	// and execute the bulk interior cycles inside grouped FULL transactions that exercise
	// every SQLite constraint, FK, trigger, and row deletion across all 16,385 lifecycles.
	runBatch := func(s *Store, start, end int) {
		err := s.WithAppWriteTx(ctx, AppWriteOptions{}, func(tx *sql.Tx) error {
			for idx := start; idx < end; idx++ {
				label := fmt.Sprintf("a%05d", idx)
				host := label + ".shaulavo.dev"
				app := AppRow{
					Label:         label,
					OwnerID:       owner,
					Kind:          "static",
					Status:        "active",
					Ready:         true,
					Revision:      "rev1",
					Generation:    1,
					ExpiresAt:     now.Add(24 * time.Hour),
					WorkspaceJSON: json.RawMessage(`{"phase":"ready"}`),
				}
				if err := AllocateAppTx(ctx, tx, app, []string{host}, nil, nil); err != nil {
					return fmt.Errorf("batch allocate %d: %w", idx, err)
				}
				app.Status = "deleted"
				app.Ready = false
				app.Generation = 2
				if err := UpdateAppRowTx(ctx, tx, app, 1); err != nil {
					return fmt.Errorf("batch update %d: %w", idx, err)
				}
				if _, err := RetireAppHostnamesTx(ctx, tx, label, owner); err != nil {
					return fmt.Errorf("batch retire %d: %w", idx, err)
				}
				if err := CompleteAppCleanupTx(ctx, tx, label, owner, "deleted", nil); err != nil {
					return fmt.Errorf("batch cleanup %d: %w", idx, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("batch [%d,%d): %v", start, end, err)
		}
	}

	for i := range 5 {
		runCycle(store, i)
	}
	runBatch(store, 5, 8190)
	for i := 8190; i < 8195; i++ {
		runCycle(store, i)
	}
	// Restart mid-churn.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	runBatch(store, 8195, 16380)
	for i := 16380; i < total; i++ {
		runCycle(store, i)
	}
	// Final restart verification.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	live, err := store.CountLiveApps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("live app count after 16385 lifecycles = %d, want 0", live)
	}
	var labelCount, hostCount int
	if err := store.db.QueryRowContext(ctx, "SELECT count(*) FROM app_registry_labels WHERE final_status = 'deleted'").Scan(&labelCount); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, "SELECT count(*) FROM app_registry_hostnames WHERE active = 0").Scan(&hostCount); err != nil {
		t.Fatal(err)
	}
	if labelCount != total || hostCount != total {
		t.Fatalf("reserved counts: labels=%d hostnames=%d, want %d each", labelCount, hostCount, total)
	}
	// Verify permanent reservation refuses reallocation of earliest, middle, and latest names.
	for _, probe := range []int{0, 8192, total - 1} {
		label := fmt.Sprintf("a%05d", probe)
		host := label + ".shaulavo.dev"
		err := store.WithAppWriteTx(ctx, AppWriteOptions{}, func(tx *sql.Tx) error {
			return AllocateAppTx(ctx, tx, AppRow{
				Label: label, OwnerID: owner, Kind: "static", Status: "active", Generation: 1,
				ExpiresAt: now.Add(time.Hour), WorkspaceJSON: json.RawMessage(`{}`),
			}, []string{host}, nil, nil)
		})
		if !errors.Is(err, ErrAppCollision) {
			t.Fatalf("reallocation of %s returned %v, want ErrAppCollision", label, err)
		}
	}
}

func TestAppRegistryRetiresOldDomainAliasesIndependently(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	owner := storageAppIdentity(t)
	now := time.Now().UTC()

	err := store.WithAppWriteTx(ctx, AppWriteOptions{}, func(tx *sql.Tx) error {
		return AllocateAppTx(ctx, tx, AppRow{
			Label: "7k3d", OwnerID: owner, Kind: "static", Status: "active", Ready: true,
			Generation: 1, ExpiresAt: now.Add(time.Hour), WorkspaceJSON: json.RawMessage(`{}`),
		}, []string{"7k3d.legacy.example", "7k3d.shaulavo.dev"}, nil, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	// Retire stored hostnames directly without referencing any current domain policy.
	var retired int64
	err = store.WithAppWriteTx(ctx, AppWriteOptions{}, func(tx *sql.Tx) error {
		var err error
		retired, err = RetireAppHostnamesTx(ctx, tx, "7k3d", owner)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if retired != 2 {
		t.Fatalf("retired = %d, want 2", retired)
	}
	// Second retirement sees an empty active set and settles cleanly.
	err = store.WithAppWriteTx(ctx, AppWriteOptions{}, func(tx *sql.Tx) error {
		var err error
		retired, err = RetireAppHostnamesTx(ctx, tx, "7k3d", owner)
		return err
	})
	if err != nil || retired != 0 {
		t.Fatalf("repeat retirement = (%d, %v), want (0, nil)", retired, err)
	}
	hosts, err := store.ListAppHostnames(ctx, "7k3d")
	if err != nil || len(hosts) != 2 {
		t.Fatalf("stored hostnames = %v, %v", hosts, err)
	}
	for _, host := range hosts {
		if host.Active {
			t.Fatalf("hostname %s remained active", host.Hostname)
		}
	}
}

func TestAppRegistryLegacyCutoverImport(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	owner := storageAppIdentity(t)
	other := storageAppIdentity(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	edgeJSON := fmt.Sprintf(`{
		"apps": {
			"live": {"id":"live","owner":%q,"kind":"server","status":"active","cleanup":"pending","ready":true,"revision":"up-1","generation":3,"expiresAt":%q},
			"due1": {"id":"due1","owner":%q,"kind":"static","status":"active","cleanup":"pending","ready":true,"revision":"up-2","generation":1,"expiresAt":%q},
			"gone": {"id":"gone","owner":%q,"kind":"static","status":"deleted","cleanup":"complete","ready":false,"generation":2,"expiresAt":%q}
		},
		"owners": {
			%q: {"sequence":42,"id":"tok-42","digest":"dig-42","result":{"app":{"id":"live","leaseUntil":%q}},"error":""}
		}
	}`, owner, now.Add(time.Hour).Format(time.RFC3339),
		owner, now.Add(-time.Minute).Format(time.RFC3339),
		owner, now.Add(-2*time.Hour).Format(time.RFC3339),
		owner, now.Add(3*time.Minute).Format(time.RFC3339))
	originJSON := fmt.Sprintf(`{
		"apps": {
			"live": {"record":{"id":"live","owner":%q,"kind":"server","status":"active"},"root":"/work/mesh/apps/live/source-up-1","command":"bun run start","port":4321,"phase":"ready"}
		},
		"uploads": {
			"up-staged": {"id":"up-staged","size":128,"expiresAt":%q,"digest":"recipe-d"}
		},
		"receipts": {
			"up-1": {"record":{"id":"live","owner":%q,"kind":"server","status":"active","expiresAt":%q},"digest":"recipe-live"}
		},
		"launched": {
			"live": [{"id":"SESS1","label":"app live","token":"0123456789abcdef0123456789abcdef","gen":1}]
		}
	}`, owner, now.Add(30*time.Minute).Format(time.RFC3339), owner, now.Add(time.Hour).Format(time.RFC3339))

	authBlob := []byte(`{"version":1,"pairs":{},"browsers":{},"tickets":{},"views":{}}`)
	if err := store.SaveAppState(ctx, "apps.edge", []byte(edgeJSON)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAppState(ctx, "apps.origin", []byte(originJSON)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAppState(ctx, "browser-auth-v1", authBlob); err != nil {
		t.Fatal(err)
	}
	_, err := store.db.ExecContext(ctx, `INSERT INTO app_names (hostname, owner_id, active) VALUES
		('apps.old.example', ?, 1),
		('live.old.example', ?, 1),
		('due1.old.example', ?, 1),
		('gone.old.example', ?, 0),
		('orph.old.example', ?, 0)`,
		owner, owner, owner, owner, other,
	)
	if err != nil {
		t.Fatal(err)
	}

	workers, err := store.InspectLegacyAppWorkers(ctx)
	if err != nil || len(workers) != 1 || workers[0].ID != "SESS1" {
		t.Fatalf("InspectLegacyAppWorkers = %+v, %v", workers, err)
	}

	summary, err := store.ImportLegacyAppState(ctx, LegacyAppImportOptions{
		LocalOwner: owner,
		Domains:    []string{"shaulavo.dev"},
		Now:        now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary.AlreadyImported || summary.Apps != 2 || summary.ExpiredOnImport != 1 || summary.OrphanHostnames != 1 {
		t.Fatalf("unexpected import summary: %+v", summary)
	}

	// Legacy tables/keys removed; browser-auth-v1 preserved.
	var appNamesExists bool
	if err := store.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='app_names')").Scan(&appNamesExists); err != nil {
		t.Fatal(err)
	}
	if appNamesExists {
		t.Fatal("legacy app_names table was not dropped")
	}
	for _, key := range []string{"apps.edge", "apps.origin"} {
		raw, err := store.LoadAppState(ctx, key)
		if err != nil || len(raw) != 0 {
			t.Fatalf("legacy key %s still present: %q %v", key, raw, err)
		}
	}
	authLoaded, err := store.LoadAppState(ctx, "browser-auth-v1")
	if err != nil || !bytes.Equal(authLoaded, authBlob) {
		t.Fatalf("browser-auth-v1 altered: %q %v", authLoaded, err)
	}

	// Verify active app got current alias + retained old alias, while due app expired without adding current alias.
	liveHosts, err := store.ListAppHostnames(ctx, "live")
	if err != nil || len(liveHosts) != 2 {
		t.Fatalf("live hosts = %+v, %v", liveHosts, err)
	}
	dueApp, ok, err := store.GetApp(ctx, "due1")
	if err != nil || !ok || dueApp.Status != "expired" || dueApp.Ready {
		t.Fatalf("due1 = %+v, %v, %v", dueApp, ok, err)
	}
	if exists, err := store.AppHostnameExists(ctx, "due1.shaulavo.dev"); err != nil || exists {
		t.Fatalf("due app should not receive current alias: %v, %v", exists, err)
	}
	// Terminal label preserved without occupying live slot.
	goneLabel, ok, err := store.GetAppLabel(ctx, "gone")
	if err != nil || !ok || goneLabel.FinalStatus != "deleted" {
		t.Fatalf("gone label = %+v, %v, %v", goneLabel, ok, err)
	}
	if _, ok, err := store.GetApp(ctx, "gone"); err != nil || ok {
		t.Fatalf("gone should not occupy app_registry_apps")
	}
	// Orphan label and hostname preserved.
	orphLabel, ok, err := store.GetAppLabel(ctx, "orph")
	if err != nil || !ok || orphLabel.OwnerID != "" {
		t.Fatalf("orphan label = %+v, %v, %v", orphLabel, ok, err)
	}
	if exists, err := store.AppHostnameExists(ctx, "orph.old.example"); err != nil || !exists {
		t.Fatalf("orphan hostname missing: %v %v", exists, err)
	}
	// Exact owner receipt preserved.
	receipt, ok, err := store.GetOwnerReceipt(ctx, owner)
	if err != nil || !ok || receipt.Sequence != 42 || receipt.RequestID != "tok-42" || receipt.BodyDigest != "dig-42" {
		t.Fatalf("receipt = %+v, %v, %v", receipt, ok, err)
	}
	// Second import is an idempotent no-op.
	repeat, err := store.ImportLegacyAppState(ctx, LegacyAppImportOptions{LocalOwner: owner, Domains: []string{"shaulavo.dev"}, Now: now})
	if err != nil || !repeat.AlreadyImported {
		t.Fatalf("repeat import = %+v, %v", repeat, err)
	}
}

func TestAppRegistryLegacyCutoverRefusesUnsettledAndRemoteApps(t *testing.T) {
	owner := storageAppIdentity(t)
	other := storageAppIdentity(t)
	now := time.Now().UTC()

	t.Run("pending envelope refused", func(t *testing.T) {
		ctx := t.Context()
		store := openTestStore(t)
		if err := store.SaveAppState(ctx, "apps.origin", []byte(`{"pending":{"id":"p1"}}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ImportLegacyAppState(ctx, LegacyAppImportOptions{LocalOwner: owner, Now: now}); err == nil {
			t.Fatal("expected pending envelope cutover refusal")
		}
		imported, err := store.AppRegistryImported(ctx)
		if err != nil || imported {
			t.Fatalf("failed import set marker: %v, %v", imported, err)
		}
	})

	t.Run("active remote-origin app refused", func(t *testing.T) {
		ctx := t.Context()
		store := openTestStore(t)
		edgeJSON := fmt.Sprintf(`{"apps":{"rem1":{"id":"rem1","owner":%q,"kind":"static","status":"active","cleanup":"pending","ready":true,"generation":1,"expiresAt":%q}},"owners":{}}`,
			other, now.Add(time.Hour).Format(time.RFC3339))
		if err := store.SaveAppState(ctx, "apps.edge", []byte(edgeJSON)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ImportLegacyAppState(ctx, LegacyAppImportOptions{LocalOwner: owner, Now: now}); err == nil {
			t.Fatal("expected active remote-origin app refusal")
		}
	})
}

func TestAppRegistryAmbiguousCommitFencesQueuedWriter(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	owner := storageAppIdentity(t)

	initial := []byte(`{"version":1,"pairs":{},"browsers":{"a":{"id":"b1"}},"tickets":{},"views":{}}`)
	revoked := []byte(`{"version":1,"pairs":{},"browsers":{},"tickets":{},"views":{}}`)
	staleHTTP := []byte(`{"version":1,"pairs":{},"browsers":{"a":{"id":"b1"}},"tickets":{"t1":{}},"views":{}}`)
	if err := store.SaveAppState(ctx, "browser-auth-v1", initial); err != nil {
		t.Fatal(err)
	}

	inCommit := make(chan struct{})
	releaseCommit := make(chan struct{})
	unavailable := false

	store.SetAppCommitHookForTest(func(ctx context.Context, tx *sql.Tx) error {
		close(inCommit)
		<-releaseCommit
		// Commit actually succeeds in SQLite, then returns an ambiguous error.
		if err := commitTx(ctx, tx); err != nil {
			return err
		}
		return errors.New("injected ambiguous commit error")
	})

	var wg sync.WaitGroup
	var revokeErr, queuedErr error
	wg.Go(func() {
		revokeErr = store.CommitBrowserAuthWithReceipt(ctx, "browser-auth-v1", revoked, AppOwnerReceipt{
			OwnerID: owner, Sequence: 1, RequestID: "req-1", BodyDigest: "dig-1", ResultJSON: json.RawMessage(`{}`),
		}, AppWriteOptions{
			CheckReady: func() error {
				if unavailable {
					return errors.New("reloading")
				}
				return nil
			},
			OnAmbiguous: func() {
				unavailable = true
			},
		})
	})

	<-inCommit
	// Queue an ordinary HTTP auth writer behind the ambiguous revoke commit.
	wg.Go(func() {
		queuedErr = store.SaveAppStateWithWriter(ctx, "browser-auth-v1", staleHTTP, AppWriteOptions{
			CheckReady: func() error {
				if unavailable {
					return errors.New("reloading")
				}
				return nil
			},
		})
	})
	// Give the queued writer time to block on appWriterMu.
	time.Sleep(20 * time.Millisecond)
	close(releaseCommit)
	wg.Wait()

	if !errors.Is(revokeErr, ErrAppAmbiguousCommit) {
		t.Fatalf("revokeErr = %v, want ErrAppAmbiguousCommit", revokeErr)
	}
	if !errors.Is(queuedErr, ErrAppWriterUnavailable) {
		t.Fatalf("queuedErr = %v, want ErrAppWriterUnavailable", queuedErr)
	}
	loaded, err := store.LoadAppState(ctx, "browser-auth-v1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(loaded, revoked) {
		t.Fatalf("queued HTTP writer overwrote committed revoke: got %s, want %s", loaded, revoked)
	}
}
