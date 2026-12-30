package local

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/release"
)

const githubReleases = "/ShaulLavo/mesh/releases"

// limitedGitHub refuses API requests the way GitHub does once an address has
// used its hourly allowance, while github.com keeps serving releases.
type limitedGitHub struct{ f *updateFixture }

func (g limitedGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	path, project := strings.CutPrefix(r.URL.Path, githubReleases)
	switch {
	case r.URL.Scheme != "https" || r.URL.Host != "github.com" || !project:
		w.WriteHeader(http.StatusForbidden)
	case path == "/latest":
		w.Header().Set("Location", "https://github.com"+githubReleases+"/tag/"+g.f.tag)
		w.WriteHeader(http.StatusFound)
	default:
		served := r.Clone(r.Context())
		served.URL.Path = path
		g.f.serve(w, served)
	}
	response := w.Result()
	response.Request = r
	return response, nil
}

func TestUpdatesWhileGitHubAPIRefusesRequests(t *testing.T) {
	f := newUpdateFixture(t)
	u := New(f.u.stateDir, f.u.executable, f.u.build, f.u.ready)
	u.key, u.launch, u.http = f.u.key, f.u.launch, &http.Client{Transport: limitedGitHub{f}}
	t.Cleanup(func() {
		if u.handoff != nil {
			_ = u.handoff.Close()
		}
	})
	if installed, err := u.Check(t.Context()); !installed || err != nil {
		t.Fatalf("installed=%v err=%v", installed, err)
	}
	assertBinary(t, u.executable, f.binary)
}

func TestUnusableLatestReleaseIsReportedAndRetried(t *testing.T) {
	answer := func(code int, location string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(code)
		}
	}
	redirect := func(location string) http.HandlerFunc { return answer(http.StatusFound, location) }
	malformed := "/releases/tag/%zz" + strings.Repeat("x", 5000)
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	for _, tc := range []struct {
		name   string
		latest http.HandlerFunc
		want   string
	}{
		{"no release", redirect("/releases"), "no published Mesh release"},
		{"missing project", status(http.StatusNotFound), "HTTP 404"},
		{"rate limited", status(http.StatusTooManyRequests), "HTTP 429"},
		{"server error", status(http.StatusServiceUnavailable), "HTTP 503"},
		{"page without redirect", status(http.StatusOK), "HTTP 200"},
		{"redirect without address", status(http.StatusFound), "no Location header"},
		{"malformed address", redirect(malformed), "failed to parse Location header"},
		{"malformed choice", answer(http.StatusMultipleChoices, malformed), "find the latest Mesh release: parse"},
		{"long address", redirect("/releases/tag/" + strings.Repeat("x", 5000)), "not a stable Mesh tag"},
		{"other host", redirect("https://example.test/releases/tag/" + nextTag), "not a stable Mesh tag"},
		{"other project", redirect("/other/releases/tag/" + nextTag), "not a stable Mesh tag"},
		{"other page", redirect("/login?return_to=/releases/tag/" + nextTag), "not a stable Mesh tag"},
		{"path below a tag", redirect("/releases/tag/" + nextTag + "/../../other"), "not a stable Mesh tag"},
		{"query after a tag", redirect("/releases/tag/" + nextTag + "?next=1"), "not a stable Mesh tag"},
		{"prerelease", redirect("/releases/tag/" + nextTag + "-rc.1"), "not a stable Mesh tag"},
		{"no version", redirect("/releases/tag/nightly"), "not a stable Mesh tag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.setLatest(tc.latest)
			checkRefusedThenInstalled(t, f, tc.want, 1, func() { f.setLatest(nil) })
		})
	}
}

func TestReleaseWithFilesStillUploadingIsRetried(t *testing.T) {
	for i, name := range []string{ManifestName, SignatureName, assetNames[release.CurrentPlatform()]} {
		t.Run(name, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.setMissing(name)
			want := name + ": HTTP 404; the release may still be uploading"
			checkRefusedThenInstalled(t, f, want, i+2, func() { f.setMissing("") })
		})
	}
}

// checkRefusedThenInstalled expects one check to stop at its last request with a
// short error, and the next one to install the release once publish repaired it.
func checkRefusedThenInstalled(t *testing.T, f *updateFixture, want string, requests int, publish func()) {
	t.Helper()
	installed, err := f.u.Check(t.Context())
	if installed || err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("installed=%v err=%v, want %q", installed, err, want)
	}
	if len(err.Error()) > 500 {
		t.Fatalf("the error has %d characters: %v", len(err.Error()), err)
	}
	if got := f.paths(); len(got) != requests {
		t.Fatalf("requests = %v, want %d", got, requests)
	}
	assertBinary(t, f.u.executable, oldBinary)
	publish()
	if installed, err := f.u.Check(t.Context()); !installed || err != nil {
		t.Fatalf("next check: installed=%v err=%v", installed, err)
	}
}

func (f *updateFixture) setLatest(latest http.HandlerFunc) {
	f.serveMu.Lock()
	defer f.serveMu.Unlock()
	f.latest = latest
}

func (f *updateFixture) setMissing(name string) {
	f.serveMu.Lock()
	defer f.serveMu.Unlock()
	f.missing = name
}
