package local

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/testenv"
)

const (
	currentTag = "v0.1.6"
	nextTag    = "v0.1.7"
	oldBinary  = "previous Mesh executable"
)

type updateFixture struct {
	u         *Updater
	tag       string
	binary    string
	manifest  Manifest
	signature []byte
	private   ed25519.PrivateKey
	requests  []string
	interrupt bool
	missing   string           // a release file that is not uploaded yet
	latest    http.HandlerFunc // replaces the redirect to tag
	serveMu   sync.Mutex
}

func newUpdateFixture(t *testing.T) *updateFixture {
	t.Helper()
	dir := testenv.SocketTempDir(t)
	platform := release.CurrentPlatform()
	u := New(dir, filepath.Join(dir, "mesh"), release.Build{Version: currentTag, Platform: platform,
		Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(oldBinary))), StateVersion: 19, WorkerProtocol: 1}, func() bool { return true })
	if err := os.WriteFile(u.executable, []byte(oldBinary), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(u.executable, 0700); err != nil { //nolint:gosec // this private fixture must be executable for the version probe
		t.Fatal(err)
	}
	pub, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	u.key = pub
	u.launch = func(_ context.Context, record trialRecord, _ *os.File) (*os.File, error) {
		record.WatcherPID = 1
		if err := writeTrial(dir, record); err != nil {
			return nil, err
		}
		return os.Open(os.DevNull)
	}
	t.Cleanup(func() {
		if u.handoff != nil {
			_ = u.handoff.Close()
		}
	})
	f := &updateFixture{u: u, tag: nextTag, private: private}
	f.setBinary(nextTag)
	server := httptest.NewServer(http.StripPrefix("/releases", http.HandlerFunc(f.serve)))
	t.Cleanup(server.Close)
	u.releases, u.http = server.URL+"/releases", server.Client()
	return f
}

func (f *updateFixture) setBinary(reportedTag string) {
	f.setCompatibility(reportedTag, f.u.build.StateVersion, f.u.build.WorkerProtocol)
}

func (f *updateFixture) setCompatibility(reportedTag string, schema, worker int) {
	platform := f.u.build.Platform
	f.binary = fmt.Sprintf(`#!/bin/sh
set -eu
test "$1" = version
test "$2" = --json
if command -v sha256sum >/dev/null; then
  sha=$(sha256sum "$0")
else
  sha=$(shasum -a 256 "$0")
fi
printf '{"version":"%s","platform":{"os":"%s","arch":"%s"},"digest":"%%s","stateVersion":%d,"workerProtocol":%d,"releaseChannel":"future"}\n' "${sha%%%% *}"
`, reportedTag, platform.OS, platform.Arch, schema, worker)
	sum := sha256.Sum256([]byte(f.binary))
	f.manifest = Manifest{Project: Project, Tag: f.tag}
	for platform, filename := range assetNames {
		f.manifest.Assets = append(f.manifest.Assets, Asset{platform, filename, int64(len(f.binary)), hex.EncodeToString(sum[:])})
	}
	f.sign()
}

func (f *updateFixture) sign() {
	raw, _ := json.Marshal(f.manifest)
	f.signature = ed25519.Sign(f.private, raw)
}

func (f *updateFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.serveMu.Lock()
	defer f.serveMu.Unlock()
	f.requests = append(f.requests, r.URL.Path)
	download := "/download/" + f.tag + "/"
	if f.missing != "" && r.URL.Path == download+f.missing {
		http.NotFound(w, r)
		return
	}
	switch r.URL.Path {
	case "/latest":
		if f.latest != nil {
			f.latest(w, r)
			return
		}
		http.Redirect(w, r, "/releases/tag/"+f.tag, http.StatusFound)
	case download + ManifestName:
		raw, _ := json.Marshal(f.manifest)
		_, _ = w.Write(raw)
	case download + SignatureName:
		_, _ = w.Write(f.signature)
	case download + assetNames[f.u.build.Platform]:
		if f.interrupt {
			w.Header().Set("Content-Length", strconv.Itoa(len(f.binary)))
			_, _ = w.Write([]byte(f.binary[:len(f.binary)/2]))
			return
		}
		_, _ = w.Write([]byte(f.binary))
	default:
		http.NotFound(w, r)
	}
}

func (f *updateFixture) paths() []string {
	f.serveMu.Lock()
	defer f.serveMu.Unlock()
	return append([]string(nil), f.requests...)
}

func TestSignedUpdateKeepsPreviousBinaryAndSwapsOnce(t *testing.T) {
	f := newUpdateFixture(t)
	type outcome struct {
		installed bool
		err       error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			installed, err := f.u.Check(t.Context())
			results <- outcome{installed, err}
		}()
	}
	var installed int
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.installed {
			installed++
		}
	}
	if requests := f.paths(); installed != 1 || len(requests) != 4 {
		t.Fatalf("updates=%d requests=%v", installed, requests)
	}
	assertBinary(t, f.u.executable, f.binary)
	assertBinary(t, f.u.executable+".previous", oldBinary)
	assertAbsent(t, f.u.executable+".update-candidate")
	assertAbsent(t, f.u.executable+".update-previous")
}

func TestRejectsInvalidUpdateBeforeInstalling(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*updateFixture)
		want  string
	}{
		{"bad signature", func(f *updateFixture) { f.signature[0] ^= 1 }, "invalid Mesh update signature"},
		{"other project", func(f *updateFixture) { f.manifest.Project = "other/tool"; f.sign() }, "invalid project"},
		{"other tag", func(f *updateFixture) { f.manifest.Tag = "v0.1.66"; f.sign() }, "differs from release"},
		{"other filename", func(f *updateFixture) { f.manifest.Assets[0].Filename = "other"; f.sign() }, "invalid update asset"},
		{"too many bytes", func(f *updateFixture) { f.binary += "x" }, "size differs"},
		{"different bytes", func(f *updateFixture) { f.binary = "x" + f.binary[1:] }, "executable differs"},
		{"wrong probe", func(f *updateFixture) { f.setBinary("v0.1.8") }, "different release identity"},
		{"worker protocol change", func(f *updateFixture) { f.setCompatibility(nextTag, 19, 2) }, "changes the worker protocol"},
		{"state downgrade", func(f *updateFixture) { f.setCompatibility(nextTag, 18, 1) }, "downgrade the state schema"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.serveMu.Lock()
			tc.alter(f)
			f.serveMu.Unlock()
			installed, err := f.u.Check(t.Context())
			if installed || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("installed=%v err=%v, want %q", installed, err, tc.want)
			}
			assertBinary(t, f.u.executable, oldBinary)
			assertAbsent(t, f.u.executable+".previous")
			assertAbsent(t, f.u.executable+".update-candidate")
		})
	}
}

// The watcher of a finished trial holds the installation lock until it exits,
// so a request accepted in that moment must outlive the busy lock.
func TestRequestedUpdateRunsOnceTheInstallationLockIsFree(t *testing.T) {
	f := newUpdateFixture(t)
	lock, err := lockExecutable(f.u.executable)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	updated, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		f.u.Run(ctx, func(err error) { t.Errorf("a busy lock was reported as a failure: %v", err) }, func() { close(updated) })
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	f.u.Request()
	// Give both the first and the requested check time to find the lock busy.
	time.Sleep(200 * time.Millisecond)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-updated:
	case <-time.After(30 * time.Second):
		t.Fatal("the requested update never ran after the lock was released")
	}
}

func TestUpdateSkipsSameAndEarlierReleases(t *testing.T) {
	for _, tag := range []string{currentTag, "v0.1.0"} {
		t.Run(tag, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.serveMu.Lock()
			f.tag = tag
			f.serveMu.Unlock()
			installed, err := f.u.Check(t.Context())
			if requests := f.paths(); installed || err != nil || len(requests) != 1 {
				t.Fatalf("installed=%v err=%v requests=%v", installed, err, requests)
			}
			assertBinary(t, f.u.executable, oldBinary)
		})
	}
}

func TestInterruptedUpdateLeavesManagedBinaryForRetry(t *testing.T) {
	f := newUpdateFixture(t)
	f.serveMu.Lock()
	f.interrupt = true
	f.serveMu.Unlock()
	if installed, err := f.u.Check(t.Context()); installed || err == nil {
		t.Fatalf("interrupted update: installed=%v err=%v", installed, err)
	}
	assertBinary(t, f.u.executable, oldBinary)
	assertAbsent(t, f.u.executable+".previous")
	assertAbsent(t, f.u.executable+".update-candidate")
	f.serveMu.Lock()
	f.interrupt = false
	f.serveMu.Unlock()
	if installed, err := f.u.Check(t.Context()); !installed || err != nil {
		t.Fatalf("retry interrupted update: installed=%v err=%v", installed, err)
	}
	assertBinary(t, f.u.executable+".previous", oldBinary)
}

func TestOfflineBridgeFetchesOnlyTheLatestSignedSuccessor(t *testing.T) {
	f := newUpdateFixture(t)
	f.serveMu.Lock()
	f.tag = "v0.1.12"
	f.setBinary(f.tag)
	f.serveMu.Unlock()
	if installed, err := f.u.Check(t.Context()); !installed || err != nil {
		t.Fatalf("catch-up: installed=%v err=%v", installed, err)
	}
	if got := f.paths(); len(got) != 4 || got[0] != "/latest" || !strings.HasPrefix(got[3], "/download/v0.1.12/") {
		t.Fatalf("offline bridge requested intermediate releases: %v", got)
	}
}

func TestManagedExecutableResolvesDirectorySymlinks(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(filepath.Join(home, ".local"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin, filepath.Join(home, ".local", "bin")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	actual := filepath.Join(bin, "mesh")
	if err := os.WriteFile(actual, []byte(oldBinary), 0600); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(actual)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{actual, filepath.Join(home, ".local", "bin", "mesh")} {
		if managed, err := ManagedExecutable(path); err != nil || managed != canonical {
			t.Fatalf("managed binary %s: path=%s, err=%v", path, managed, err)
		}
	}
	if err := os.Remove(actual); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "package-mesh"), actual); err != nil {
		t.Fatal(err)
	}
	if managed, err := ManagedExecutable(actual); err != nil || managed != "" {
		t.Fatalf("managed command accepted file symlink: path=%s, err=%v", managed, err)
	}
}

func assertBinary(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path) //nolint:gosec // the fixture owns both executable paths
	if err != nil || string(got) != want {
		t.Fatalf("binary %s differs: %v", filepath.Base(path), err)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be absent: %v", filepath.Base(path), err)
	}
}
