package domainpolicy

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/shaul/mesh/internal/updategate"
)

// Each case is a real process, so startup pins its catalog token exactly once.
func TestEditedPolicyStartup(t *testing.T) {
	if mode := os.Getenv("MESH_EDITED_POLICY_CASE"); mode != "" {
		editedPolicyStartup(t, mode)
		return
	}
	for _, mode := range []string{"daemon", "deployment-command", "read-only", "unchanged", "loose-mode", "stale", "busy", "activating"} {
		t.Run(mode, func(t *testing.T) {
			command := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^TestEditedPolicyStartup$")
			if runtime.GOOS != "linux" {
				executable, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				command.Path, command.Args[0] = executable, executable
			}
			command.Env = append(os.Environ(), "MESH_EDITED_POLICY_CASE="+mode)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("startup process: %v\n%s", err, output)
			}
		})
	}
}

var (
	editedBefore = Policy{Primary: "first.test", Aliases: []string{"old.test"}, LegacyCertificateDomain: "first.test"}
	editedAfter  = Policy{Primary: "first.test", Aliases: []string{"old.test", "new.test"}, LegacyCertificateDomain: "first.test"}
)

func editedPolicyStartup(t *testing.T, mode string) {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(t.TempDir(), "domains.json")
	consumerGenerationPublish(t, state, path, editedBefore)
	consumerGenerationSnapshot(t, state, "host-a")
	published, err := ReadCatalogPolicy(state)
	if err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "stale":
		editedPolicyStale(t, state, path, published)
		return
	case "busy":
		editedPolicyBusy(t, state, path, published)
		return
	case "activating":
		editedPolicyActivating(t, state, path, published)
		return
	case "unchanged":
		if err := InitializeDaemonDeployment(path, state, false); err != nil {
			t.Fatal(err)
		}
		editedPolicyExpect(t, state, published.CatalogToken, false)
		return
	}
	consumerGenerationSavePolicy(t, path, editedAfter)
	switch mode {
	case "daemon":
		err = InitializeDaemonDeployment(path, state, false)
	case "loose-mode":
		// Startup accepts a world-readable file, so publication and settlement must too.
		if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // the case proves a world-readable policy is accepted
			t.Fatal(err)
		}
		err = InitializeDaemonDeployment(path, state, false)
	case "deployment-command":
		err = InitializeDeployment(path, state, true)
	case "read-only":
		err = InitializeReadOnlyDeployment(path, state)
	}
	if err != nil {
		t.Fatal(err)
	}
	if mode == "read-only" || mode == "deployment-command" {
		editedPolicyExpect(t, state, published.CatalogToken, false)
		return
	}
	editedPolicyExpect(t, state, CatalogToken{Digest: editedAfter.Digest(), Generation: published.Generation + 1}, true)
	observed, err := ReadCatalogPolicy(state)
	if err != nil || len(observed.Affected) != 1 || observed.Affected[0] != "host-a" || len(observed.Snapshots) != 0 {
		t.Fatalf("edited policy kept the previous snapshots: %+v %v", observed, err)
	}
	if err := SettleSavedPolicy(path, editedAfter.Digest()); err != nil {
		t.Fatalf("the published generation cannot settle: %v", err)
	}
}

// A process that loaded an older file must not publish it over the newer one.
func editedPolicyStale(t *testing.T, state, path string, published CatalogPolicy) {
	t.Helper()
	consumerGenerationSavePolicy(t, path, editedAfter)
	if err := Initialize(path); err != nil {
		t.Fatal(err)
	}
	consumerGenerationSavePolicy(t, path, Policy{Primary: "first.test", Aliases: []string{"third.test"}, LegacyCertificateDomain: "first.test"})
	if err := publishEditedPolicy(path, state); err != nil {
		t.Fatal(err)
	}
	observed, err := ReadCatalogPolicy(state)
	if err != nil || observed.CatalogToken != published.CatalogToken || observed.Pending {
		t.Fatalf("a stale startup published its policy: %+v %v", observed.CatalogToken, err)
	}
}

// A held gate must fail startup, not pin the old generation as if published.
func editedPolicyBusy(t *testing.T, state, path string, published CatalogPolicy) {
	t.Helper()
	consumerGenerationSavePolicy(t, path, editedAfter)
	if err := Initialize(path); err != nil {
		t.Fatal(err)
	}
	editedPolicyWait = 2 * time.Second
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- WithCatalogGate(t.Context(), state, func(*CatalogGate) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	err := publishEditedPolicy(path, state)
	close(release)
	if gateErr := <-done; gateErr != nil {
		t.Fatal(gateErr)
	}
	if !errors.Is(err, ErrPolicyLockBusy) {
		t.Fatalf("busy gate did not fail publication: %v", err)
	}
	observed, readErr := ReadCatalogPolicy(state)
	if readErr != nil || observed.CatalogToken != published.CatalogToken {
		t.Fatalf("busy publication changed the catalog: %+v %v", observed.CatalogToken, readErr)
	}
}

// An update that starts while publication waits for the gate wins: nothing is published.
func editedPolicyActivating(t *testing.T, state, path string, published CatalogPolicy) {
	t.Helper()
	consumerGenerationSavePolicy(t, path, editedAfter)
	if err := Initialize(path); err != nil {
		t.Fatal(err)
	}
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- WithCatalogGate(t.Context(), state, func(*CatalogGate) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	published2 := make(chan error, 1)
	go func() { published2 <- publishEditedPolicy(path, state) }()
	if err := os.MkdirAll(filepath.Dir(updategate.Path(state)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(updategate.Path(state), []byte("activate"), 0o600); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-published2; err != nil {
		t.Fatal(err)
	}
	observed, err := ReadCatalogPolicy(state)
	if err != nil || observed.CatalogToken != published.CatalogToken || observed.Pending {
		t.Fatalf("publication crossed into update activation: %+v %v", observed.CatalogToken, err)
	}
}

func editedPolicyExpect(t *testing.T, state string, want CatalogToken, pending bool) {
	t.Helper()
	pinned, err := ConsumerCatalogToken(state)
	if err != nil || pinned != want {
		t.Fatalf("startup pinned %+v, want %+v (%v)", pinned, want, err)
	}
	observed, err := ReadCatalogPolicy(state)
	if err != nil || observed.CatalogToken != want || observed.Pending != pending {
		t.Fatalf("catalog is %+v pending=%v, want %+v pending=%v (%v)", observed.CatalogToken, observed.Pending, want, pending, err)
	}
}

func consumerGenerationSnapshot(t *testing.T, state, host string) {
	t.Helper()
	err := WithCatalogGate(t.Context(), state, func(gate *CatalogGate) error {
		gate.Policy.Snapshots[host] = CatalogSnapshot{Identity: host, Complete: true}
		return gate.Save()
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Settlement runs under the catalog lock, so a FIFO in place of domains.json
// must fail the read instead of waiting for a writer.
func TestSettleSavedPolicyRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "domains.json")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- SettleSavedPolicy(path, editedAfter.Digest()) }()
	select {
	case err := <-result:
		if err == nil || errors.Is(err, ErrPublicationPending) {
			t.Fatalf("settlement accepted a FIFO: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("settlement blocked on a FIFO")
	}
	if _, _, err := loadPolicyFile(path); err == nil {
		t.Fatal("startup reader accepted a FIFO")
	}
}

// The operator's path is opened as given: a search-only parent still works,
// and a symlinked parent resolves before "..".
func TestSavedPolicyReadsPathAsGiven(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "conf")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "domains.json")
	consumerGenerationSavePolicy(t, path, editedAfter)
	if err := os.Chmod(parent, 0o100); err != nil { //nolint:gosec // a search-only directory is the case under test
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) }) //nolint:gosec // directories need search permission
	if policy, present, err := ReadSavedPolicy(path); err != nil || !present || policy.Digest() != editedAfter.Digest() {
		t.Fatalf("search-only parent: %+v %v %v", policy, present, err)
	}
	if err := os.Chmod(parent, 0o700); err != nil { //nolint:gosec // directories need search permission
		t.Fatal(err)
	}

	target := filepath.Join(root, "real", "nested")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	consumerGenerationSavePolicy(t, filepath.Join(root, "real", "domains.json"), editedBefore)
	if err := os.Symlink(target, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	// Lexical cleaning would read root/domains.json; the kernel reads real/domains.json.
	consumerGenerationSavePolicy(t, filepath.Join(root, "domains.json"), editedAfter)
	linked := filepath.Join(root, "link") + "/../domains.json"
	if policy, present, err := ReadSavedPolicy(linked); err != nil || !present || policy.Digest() != editedBefore.Digest() {
		t.Fatalf("symlinked parent read another policy: %+v %v %v", policy, present, err)
	}
}

func TestSettleSavedPolicyMissingDirectoryIsPending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "domains.json")
	if err := SettleSavedPolicy(path, editedAfter.Digest()); !errors.Is(err, ErrPublicationPending) {
		t.Fatalf("missing directory: %v", err)
	}
}
