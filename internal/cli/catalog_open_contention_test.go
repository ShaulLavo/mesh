package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/testenv"
	"github.com/shaul/mesh/internal/transport"
)

func TestCatalogOpenContentionKeepsAnOptionalCache(t *testing.T) {
	for name, existingHistory := range map[string]bool{"new database": false, "pending migrations": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MESH_STATE_DIR", compactSocketTempDir(t))
			if existingHistory {
				seedCatalogMigrationHistory(t, os.Getenv("MESH_STATE_DIR"))
			}
			release := holdCatalogWriter(t, os.Getenv("MESH_STATE_DIR"))
			type openedCatalog struct {
				cache *SQLiteCatalogCache
				err   error
			}
			done := make(chan openedCatalog, 2)
			opened := make([]*SQLiteCatalogCache, 2)
			var openers sync.WaitGroup
			t.Cleanup(func() {
				release()
				openers.Wait()
				for _, cache := range opened {
					if cache == nil {
						continue
					}
					if err := cache.Close(); err != nil {
						t.Error(err)
					}
				}
			})
			for index := range opened {
				openers.Add(1)
				go func() {
					defer openers.Done()
					cache, err := OpenCatalogCache(context.Background())
					opened[index] = cache
					done <- openedCatalog{cache: cache, err: err}
				}()
			}
			timer := time.NewTimer(300 * time.Millisecond)
			defer timer.Stop()
			var result openedCatalog
			for range opened {
				select {
				case result = <-done:
					if result.err != nil || result.cache == nil {
						t.Fatalf("cache open must remain nonfatal during contention: %#v", result)
					}
				case <-timer.C:
					t.Fatal("opening the optional cache waited on another SQLite writer")
				}
			}
			host := HostRecord{ID: "host-pc", MachineName: "pc"}
			rows, err := result.cache.Load(t.Context(), host)
			var busy *sqlite.Error
			if len(rows) != 0 || !errors.As(err, &busy) || busy.Code()&0xff != 5 {
				t.Fatalf("missing-cache warning = %#v, %v, want SQLITE_BUSY", rows, err)
			}
			if _, err := result.cache.Save(t.Context(), host, nil); err != nil {
				t.Fatalf("cache open warning repeated on save: %v", err)
			}
			services, err := result.cache.LoadAllServices(t.Context(), []HostRecord{host})
			if err != nil || len(services) != 0 {
				t.Fatalf("optional service cache blocks live fan-out: %#v, %v", services, err)
			}
			servicesForHost, err := result.cache.LoadServices(t.Context(), host)
			if err != nil || len(servicesForHost) != 0 {
				t.Fatalf("cache open warning repeated on service read: %#v, %v", servicesForHost, err)
			}
			if _, err := result.cache.SaveServices(t.Context(), host, "", nil); err != nil {
				t.Fatalf("cache open warning repeated on service save: %v", err)
			}
		})
	}
}

func TestCatalogOpenContentionKeepsServiceFanoutLive(t *testing.T) {
	t.Setenv("MESH_STATE_DIR", compactSocketTempDir(t))
	token := initializeTestServicePolicy(t)
	release := holdCatalogWriter(t, os.Getenv("MESH_STATE_DIR"))
	defer release()
	cache, err := OpenCatalogCache(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Error(err)
		}
	})
	hosts := []HostRecord{{ID: "host-pc", MachineName: "pc"}, {ID: "qLbsc6bxf2DLhLKs2gwZRWw1rlAlmU5yU3vUyjhSBBQ", MachineName: "pi"}}
	rows, diagnostics, err := CollectServiceCatalog(t.Context(), hosts, 40*time.Millisecond,
		func(context.Context, HostRecord) (remoteServiceSnapshot, error) {
			return remoteServiceSnapshot{Policy: token, Services: []protocol.ServiceInfo{{Name: "api", Kind: "proxy", Target: "3000", Healthy: true}}}, nil
		}, cache)
	if err != nil || len(rows) != len(hosts) {
		t.Fatalf("live service fan-out = %#v, %v", rows, err)
	}
	for _, row := range rows {
		if !row.Live || row.Stale || row.Service.Name != "api" {
			t.Fatalf("optional cache replaced live service authority: %#v", row)
		}
	}
	if len(diagnostics) != 1 || len(unavailableServiceAliases(diagnostics)) != 0 {
		t.Fatalf("service diagnostics = %#v, want one nonfatal cache warning", diagnostics)
	}
	for _, diagnostic := range diagnostics {
		var busy *sqlite.Error
		if !errors.As(diagnostic, &busy) || busy.Code()&0xff != 5 {
			t.Fatalf("cache warning = %v, want SQLITE_BUSY", diagnostic)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cache.Load(ctx, hosts[0]); !errors.Is(err, context.Canceled) {
		t.Fatalf("disabled cache swallowed cancellation: %v", err)
	}
}

func TestConcurrentListCommandsSurviveCatalogOpenContention(t *testing.T) {
	host := setupCommandTestHost(t)
	other := &commandTestHost{host: host.host}
	other.host.MachineName = "pi"
	other.host.ID = "qLbsc6bxf2DLhLKs2gwZRWw1rlAlmU5yU3vUyjhSBBQ"
	other.host.MeshIdentity = "qLbsc6bxf2DLhLKs2gwZRWw1rlAlmU5yU3vUyjhSBBQ"
	if err := saveNamedTestHost(t, other.host); err != nil {
		t.Fatal(err)
	}
	if _, _, err := identity.LoadOrCreate(os.Getenv("MESH_STATE_DIR")); err != nil {
		t.Fatal(err)
	}
	requireVisibleWriterWait(t)
	newHostSetupContext = func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, testenv.HangTimeout)
	}
	t.Cleanup(func() { newHostSetupContext = context.WithTimeout })
	release := holdCatalogWriter(t, os.Getenv("MESH_STATE_DIR"))
	type commandResult struct {
		stdout string
		stderr string
		err    error
	}
	done := make(chan commandResult, 2)
	var commands sync.WaitGroup
	t.Cleanup(func() { release(); commands.Wait() })
	for range 2 {
		commands.Add(1)
		go func() {
			defer commands.Done()
			stdout, stderr, err := executeCommand(t, Dependencies{
				DialControl: func(ctx context.Context, queried HostRecord) (transport.Conn, error) {
					if queried.ID == host.host.ID {
						return host.dial(ctx, queried)
					}
					return other.dial(ctx, queried)
				},
				Now: func() time.Time { return commandTestTime },
			}, "ls", "--timeout", testenv.HangTimeout.String())
			done <- commandResult{stdout: stdout, stderr: stderr, err: err}
		}()
	}
	hang := time.NewTimer(testenv.HangTimeout)
	defer hang.Stop()
	sample := time.NewTicker(time.Millisecond)
	defer sample.Stop()
	for finished := 0; finished < 2; {
		select {
		case result := <-done:
			finished++
			if result.err != nil || strings.Count(result.stdout, "7K3D") != 2 {
				t.Fatalf("live list failed during cache contention: %+v", result)
			}
			if warnings := strings.Count(result.stderr, "live results could not be cached"); warnings != 1 {
				t.Fatalf("cache warnings = %d, want one per command: %q", warnings, result.stderr)
			}
			if !strings.Contains(result.stderr, "SQLITE_BUSY") {
				t.Fatalf("cache warning = %q, want SQLITE_BUSY", result.stderr)
			}
		case <-sample.C:
			if goroutinesWithStack(sqliteWaitFrame)+goroutinesWithStack(migrationRetryFrame) != 0 {
				t.Fatal("concurrent list commands waited on the optional cache writer lock")
			}
		case <-hang.C:
			t.Fatal("concurrent list commands did not finish")
		}
	}
}

// A command that waits for another writer has one of these on its stack: SQLite
// sleeps in the first, and Goose tries again once a second below the second.
const (
	sqliteWaitFrame     = "_sqliteDefaultBusyCallback"
	migrationRetryFrame = "tryEnsureVersionTable"
)

// requireVisibleWriterWait proves that an open that does wait shows both frames,
// so that a renamed library function cannot silence the check.
func requireVisibleWriterWait(t *testing.T) {
	t.Helper()
	stateDir := compactSocketTempDir(t)
	release := holdCatalogWriter(t, stateDir)
	waited := make(chan error, 1)
	go func() {
		store, err := storage.Open(context.Background(), filepath.Join(stateDir, catalogDatabaseName))
		if err == nil {
			err = store.Close()
		}
		waited <- err
	}()
	for goroutinesWithStack(sqliteWaitFrame, migrationRetryFrame) == 0 {
		select {
		case err := <-waited:
			t.Fatalf("an open behind another writer never showed its wait: %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	release()
	if err := <-waited; err != nil {
		t.Fatalf("open after the writer was free: %v", err)
	}
}
