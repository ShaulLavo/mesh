package cli

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/storage"
)

func seedCatalogMigrationHistory(t *testing.T, stateDir string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(stateDir, catalogDatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	store, err := database.NewStore(database.DialectSQLite3, goose.DefaultTablename)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateVersionTable(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if err := store.Insert(t.Context(), db, database.InsertRequest{Version: 0}); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogOpenDuringMigrationKeepsCacheOptional(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("MESH_STATE_DIR", stateDir)
	seedCatalogMigrationHistory(t, stateDir)
	release := holdCatalogWriter(t, stateDir)
	cache, err := OpenCatalogCache(t.Context())
	if err != nil {
		t.Fatalf("concurrent cache migration blocked live queries: %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	if cache.store != nil {
		t.Fatal("opened cache while pending migrations could not be written")
	}
	if _, err := cache.LoadAllServices(t.Context(), nil); err != nil {
		t.Fatalf("loading an empty catalog during migration: %v", err)
	}
	host := HostRecord{ID: "host-pc", MachineName: "pc"}
	if _, err := cache.LoadServices(t.Context(), host); err == nil {
		t.Fatal("optional migration did not report its diagnostic")
	}
	if _, err := cache.LoadServices(t.Context(), host); err != nil {
		t.Fatalf("optional migration diagnostic repeated: %v", err)
	}
	release()
	reopened, err := OpenCatalogCache(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if reopened.store == nil {
		t.Fatal("cache did not recover after the competing writer released SQLite")
	}
	host.MeshIdentity = "identity-pc"
	service := protocol.ServiceInfo{Name: "api", Kind: "proxy", Target: "3000"}
	if saved, err := reopened.SaveServices(t.Context(), host, "", []protocol.ServiceInfo{service}); !saved || err != nil {
		t.Fatalf("reopened cache could not write its service schema: %t, %v", saved, err)
	}
}

func TestCatalogMigrationDivergenceRemainsFatal(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("MESH_STATE_DIR", stateDir)
	seedCatalogMigrationHistory(t, stateDir)
	db, err := sql.Open("sqlite", filepath.Join(stateDir, catalogDatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	// Unrecorded schema changes are permanent divergence, not a competing commit.
	if _, err := db.ExecContext(t.Context(), "CREATE TABLE hosts (id TEXT)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		cache, err := OpenCatalogCache(t.Context())
		if cache != nil {
			t.Cleanup(func() { _ = cache.Close() })
		}
		var partial *goose.PartialError
		if cache != nil || !errors.As(err, &partial) || errors.Is(err, storage.ErrAdvisoryMigrationUnavailable) {
			t.Fatalf("divergent cache migration = %v, cache = %#v, want original fatal error", err, cache)
		}
	}
	store, err := storage.Open(t.Context(), filepath.Join(stateDir, catalogDatabaseName))
	if store != nil {
		t.Cleanup(func() { _ = store.Close() })
	}
	var partial *goose.PartialError
	if !errors.As(err, &partial) || errors.Is(err, storage.ErrAdvisoryMigrationUnavailable) {
		t.Fatalf("authoritative migration failure = %v, want original fatal error", err)
	}
}
