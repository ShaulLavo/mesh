package storage

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"

	"github.com/shaul/mesh/db/migrations"
	"github.com/shaul/mesh/internal/release"
)

func TestDropMCPMigrationRefusesNonemptyTablesAndAdvancesEmpty(t *testing.T) {
	cases := []struct {
		name           string
		insertService  bool
		insertInstance bool
		wantErr        string
	}{
		{name: "both_empty"},
		{name: "nonempty_services", insertService: true, wantErr: "mcp_services"},
		{name: "nonempty_instances", insertInstance: true, wantErr: "mcp_instances"},
		{name: "both_nonempty", insertService: true, insertInstance: true, wantErr: "mcp_services"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "mesh.db")
			seedV17Database(t, dbPath, tc.insertService, tc.insertInstance)

			store, err := Open(t.Context(), dbPath)
			if tc.wantErr != "" {
				assertDropMCPRefused(t, dbPath, store, err, tc.wantErr, tc.insertService, tc.insertInstance)
				clearMCPTablesAndVerifyUpgrade(t, dbPath)
				return
			}
			if err != nil {
				t.Fatalf("Open empty v17 database: %v", err)
			}
			defer func() { _ = store.Close() }()
			assertMCPTablesDropped(t, store.db)
		})
	}
}

func seedV17Database(t *testing.T, dbPath string, insertService, insertInstance bool) {
	t.Helper()
	dsn, err := sqliteDSN(dbPath, sqliteBusyTimeout)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(sqliteDriver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	v17FS := migrationsUpTo(t, 17)
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, v17FS, goose.WithTableName(goose.DefaultTablename))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	if insertService {
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO mcp_services (id, name, revision, transport, record) VALUES ('0123456789abcdef0123456789abcdef', 'svc', 1, 'stdio', '{}')`,
		); err != nil {
			t.Fatal(err)
		}
	}
	if insertInstance {
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO mcp_instances (id, service_id, record) VALUES ('fedcba9876543210fedcba9876543210', '0123456789abcdef0123456789abcdef', '{}')`,
		); err != nil {
			t.Fatal(err)
		}
	}
}

func migrationsUpTo(t *testing.T, maxVersion int) fs.FS {
	t.Helper()
	entries, err := migrations.Files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	subset := fstest.MapFS{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		if name >= "00018_" && maxVersion < 18 {
			continue
		}
		data, err := migrations.Files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		subset[name] = &fstest.MapFile{Data: data}
	}
	return subset
}

func assertDropMCPRefused(t *testing.T, dbPath string, store *Store, err error, wantErr string, wantSvc, wantInst bool) {
	t.Helper()
	if store != nil {
		_ = store.Close()
	}
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("Open error = %v, want substring %q", err, wantErr)
	}
	dsn, err := sqliteDSN(dbPath, sqliteBusyTimeout)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(sqliteDriver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if ver := currentGooseVersion(t, db); ver != 17 {
		t.Fatalf("goose version after refusal = %d, want 17", ver)
	}
	assertRowCount(t, db, "mcp_services", boolToInt(wantSvc))
	assertRowCount(t, db, "mcp_instances", boolToInt(wantInst))
}

func clearMCPTablesAndVerifyUpgrade(t *testing.T, dbPath string) {
	t.Helper()
	dsn, err := sqliteDSN(dbPath, sqliteBusyTimeout)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(sqliteDriver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM mcp_instances; DELETE FROM mcp_services;`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	store, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("Open after clearing hosted MCP tables: %v", err)
	}
	defer func() { _ = store.Close() }()
	assertMCPTablesDropped(t, store.db)
}

func assertMCPTablesDropped(t *testing.T, db *sql.DB) {
	t.Helper()
	if ver := currentGooseVersion(t, db); ver != int64(release.CurrentStateVersion) {
		t.Fatalf("goose version = %d, want %d", ver, release.CurrentStateVersion)
	}
	for _, table := range []string{"mcp_services", "mcp_instances"} {
		var exists int
		if err := db.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table,
		).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists != 0 {
			t.Fatalf("table %s still exists after migration 00018", table)
		}
	}
}

func currentGooseVersion(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var version int64
	if err := db.QueryRowContext(t.Context(),
		`SELECT version_id FROM goose_db_version ORDER BY id DESC LIMIT 1`,
	).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

func assertRowCount(t *testing.T, db *sql.DB, table string, want int) {
	t.Helper()
	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("%s row count = %d, want %d", table, count, want)
	}
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
