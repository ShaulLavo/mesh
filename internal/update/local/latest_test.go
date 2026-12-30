package local

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
