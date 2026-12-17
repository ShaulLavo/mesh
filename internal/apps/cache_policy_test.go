package apps

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

const immutableAsset = "public, max-age=31536000, immutable"

func TestPrivateCachePolicy(t *testing.T) {
	tests := []struct {
		name     string
		upstream []string
		want     string
	}{
		{"absent", nil, "no-store"},
		{"empty", []string{" , "}, "no-store"},
		{"public immutable", []string{immutableAsset}, "private, max-age=31536000, immutable"},
		{"public alone", []string{"Public"}, "private"},
		{"implicit", []string{"max-age=60"}, "private, max-age=60"},
		{"already private", []string{"private, max-age=60"}, "private, max-age=60"},
		{"revalidate", []string{"no-cache"}, "private, no-cache"},
		{"shared lifetime", []string{"s-maxage=600, max-age=60"}, "private, max-age=60"},
		{"app no-store", []string{"public, No-Store, max-age=60"}, "no-store"},
		{"split headers", []string{"public", "max-age=60"}, "private, max-age=60"},
		{"split no-store", []string{"public, max-age=60", "no-store"}, "no-store"},
		{"qualified private", []string{`private="X-A, X-B", max-age=60`}, "private, max-age=60"},
		{"qualified no-cache", []string{`no-cache="X-A, X-B", max-age=60`}, `private, no-cache="X-A, X-B", max-age=60`},
		{"unterminated quote", []string{`x="a, no-store`}, "no-store"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := privateCachePolicy(tt.upstream); got != tt.want {
				t.Fatalf("policy = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUpgradeResponseIsNotStored(t *testing.T) {
	response := &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: http.Header{
		"Cache-Control": {immutableAsset}, "Content-Type": {"text/javascript"},
	}}
	setPrivateCachePolicy(response)
	if got := response.Header.Values("Cache-Control"); !slices.Equal(got, []string{"no-store"}) {
		t.Fatalf("Cache-Control = %q, want only no-store", got)
	}
}

// cacheFixture runs a server app whose status, type and policy come from the query.
func cacheFixture(t *testing.T) (f *unifiedFixture, app Record, view *http.Cookie) {
	t.Helper()
	f = newUnifiedFixture(t)
	owner := f.pairBrowser(t)
	upload, digest := f.uploadFiles(t, map[string]string{"app.txt": "v1"})
	result, err := f.holder.Handle(context.Background(), Request{
		Action: "create", Kind: kindServer, Command: "srv", Port: 18080, UploadID: upload, Digest: digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	app = *result.App
	f.workers.mu.Lock()
	defer f.workers.mu.Unlock()
	for _, server := range f.workers.servers {
		server.Config.Handler = http.HandlerFunc(serveCacheFixture)
	}
	return f, app, f.viewCookieFor(t, owner, app.ID)
}

func serveCacheFixture(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Has("abort") {
		panic(http.ErrAbortHandler)
	}
	for _, policy := range query["policy"] {
		w.Header().Add("Cache-Control", policy)
	}
	w.Header()["Content-Type"] = query["type"]
	switch query.Get("status") {
	case "304":
		w.WriteHeader(http.StatusNotModified)
	case "302":
		w.Header().Set("Location", "/next")
		w.WriteHeader(http.StatusFound)
	case "404":
		w.WriteHeader(http.StatusNotFound)
	case "500":
		w.WriteHeader(http.StatusInternalServerError)
	default:
		_, _ = w.Write([]byte("<!doctype html>body"))
	}
}

func (f *unifiedFixture) get(app Record, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, URL(app.ID)+target, nil)
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	f.holder.ServeHost(response, request, app.ID+"."+Domain())
	return response
}

func requireCacheControl(t *testing.T, response *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("status = %d, want %d: %s", response.Code, status, response.Body.String())
	}
	if got := response.Result().Header.Values("Cache-Control"); !slices.Equal(got, []string{want}) {
		t.Fatalf("Cache-Control = %q, want only %q", got, want)
	}
}

func TestProxiedAppCacheControl(t *testing.T) {
	f, app, view := cacheFixture(t)
	const script = "text/javascript"
	const privateImmutable = "private, max-age=31536000, immutable"
	tests := []struct {
		name   string
		query  url.Values
		status int
		want   string
	}{
		{"hashed asset", url.Values{"type": {script}, "policy": {immutableAsset}}, 200, privateImmutable},
		{"split policy", url.Values{"type": {script}, "policy": {"public", "max-age=31536000", "immutable"}}, 200, privateImmutable},
		{"revalidated asset", url.Values{"status": {"304"}, "policy": {immutableAsset}}, 304, privateImmutable},
		{"asset without policy", url.Values{"type": {script}}, 200, "no-store"},
		{"app no-store", url.Values{"type": {script}, "policy": {"no-store"}}, 200, "no-store"},
		{"html", url.Values{"type": {"text/html; charset=utf-8"}, "policy": {immutableAsset}}, 200, "no-store"},
		{"xhtml", url.Values{"type": {"application/xhtml+xml"}, "policy": {immutableAsset}}, 200, "no-store"},
		{"malformed html type", url.Values{"type": {"text/html; charset"}, "policy": {immutableAsset}}, 200, "no-store"},
		{"untyped", url.Values{"policy": {immutableAsset}}, 200, "no-store"},
		{"redirect", url.Values{"status": {"302"}, "type": {script}, "policy": {immutableAsset}}, 302, "no-store"},
		{"not found", url.Values{"status": {"404"}, "type": {script}, "policy": {immutableAsset}}, 404, "no-store"},
		{"app error", url.Values{"status": {"500"}, "type": {script}, "policy": {immutableAsset}}, 500, "no-store"},
		{"upstream failure", url.Values{"abort": {"1"}}, 503, "no-store"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireCacheControl(t, f.get(app, "/asset?"+tt.query.Encode(), view), tt.status, tt.want)
		})
	}
}

func TestNotModifiedWithoutPolicyKeepsStoredOne(t *testing.T) {
	f, app, view := cacheFixture(t)
	response := f.get(app, "/asset?status=304", view)
	if response.Code != http.StatusNotModified {
		t.Fatalf("status = %d, want 304", response.Code)
	}
	if got := response.Result().Header.Values("Cache-Control"); len(got) != 0 {
		t.Fatalf("Cache-Control = %q, want none so the stored policy stays", got)
	}
}

func TestAppGateResponsesAreNotStored(t *testing.T) {
	f, app, view := cacheFixture(t)
	asset := "/asset?" + url.Values{"type": {"text/javascript"}, "policy": {immutableAsset}}.Encode()

	t.Run("unauthorized", func(t *testing.T) {
		requireCacheControl(t, f.get(app, asset), http.StatusSeeOther, "no-store")
	})
	t.Run("view start", func(t *testing.T) {
		requireCacheControl(t, f.get(app, "/.mesh-app/view-start"), http.StatusSeeOther, "no-store")
	})
	t.Run("view start without certificate", func(t *testing.T) {
		runtime := f.holder.RuntimeForTest()
		ready := runtime.cfg.ViewHostReady
		runtime.cfg.ViewHostReady = func(string) bool { return false }
		defer func() { runtime.cfg.ViewHostReady = ready }()
		requireCacheControl(t, f.get(app, "/.mesh-app/view-start"), http.StatusServiceUnavailable, "no-store")
	})
	t.Run("bad view ticket", func(t *testing.T) {
		requireCacheControl(t, f.get(app, "/?mesh_view=bad", view), http.StatusForbidden, "no-store")
	})
	t.Run("after delete", func(t *testing.T) {
		requireCacheControl(t, f.get(app, asset, view), http.StatusOK, "private, max-age=31536000, immutable")
		if _, err := f.holder.Handle(context.Background(), Request{Action: "delete", ID: app.ID}); err != nil {
			t.Fatal(err)
		}
		requireCacheControl(t, f.get(app, asset, view), http.StatusSeeOther, "no-store")
	})
}

func TestStaticAppIsNotStored(t *testing.T) {
	f := newUnifiedFixture(t)
	// A static app cannot state a policy, and its file names prove nothing:
	// "app-Section2.js" looks exactly like a bundler hash.
	app := f.createStatic(t, map[string]string{"index.html": "ok", "app-Section2.js": "ok"})
	view := f.viewCookieFor(t, f.pairBrowser(t), app.ID)
	for target, status := range map[string]int{"/": 200, "/app-Section2.js": 200, "/missing.js": 404} {
		t.Run(strings.TrimPrefix(target, "/"), func(t *testing.T) {
			requireCacheControl(t, f.get(app, target, view), status, "no-store")
		})
	}
}
