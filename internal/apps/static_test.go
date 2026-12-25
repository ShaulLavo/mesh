package apps

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

const isolationRules = `# All documents and workers
/*
  Cross-Origin-Opener-Policy: same-origin
  Cross-Origin-Embedder-Policy: require-corp
  Cross-Origin-Resource-Policy: same-origin
  Cache-Control: public, max-age=60, s-maxage=600

/assets/*.wasm
  cache-control: public, max-age=31536000, immutable
/assets/live.wasm
  Cache-Control: no-cache
`

type staticViewer struct {
	*unifiedFixture
	app    Record
	cookie *http.Cookie
}

func newStaticViewer(t *testing.T, files map[string]string) staticViewer {
	t.Helper()
	f := newUnifiedFixture(t)
	app := f.createStatic(t, files)
	return staticViewer{f, app, f.viewCookieFor(t, f.pairBrowser(t), app.ID)}
}

func (v staticViewer) request(method, target, accept string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, URL(v.app.ID)+target, nil)
	req.AddCookie(v.cookie)
	if accept != "" {
		req.Header.Set("Accept-Encoding", accept)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	v.holder.ServeHost(w, req, v.app.ID+"."+Domain())
	return w
}

func TestStaticHeaderRules(t *testing.T) {
	v := newStaticViewer(t, map[string]string{
		"_headers": isolationRules, "index.html": "page", "index.html.gz": "index sidecar",
		"assets/live.wasm": "live", "assets/nested/main.wasm": "module", "main.js": "script",
	})
	for target, policy := range map[string]string{
		"/": "no-store", "/index.html": "no-store", "/assets/live%2ewasm?cache=1": "private, no-cache",
		"/assets/nested/main.wasm": "private, max-age=31536000, immutable", "/main.js": "private, max-age=60",
	} {
		w := v.request("GET", target, "")
		requireCacheControl(t, w, 200, policy)
		h := w.Header()
		if h.Get("Cross-Origin-Opener-Policy") != "same-origin" || h.Get("Cross-Origin-Embedder-Policy") != "require-corp" || h.Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Errorf("%s isolation headers: %v", target, h)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "SAMEORIGIN" || h.Get("Content-Security-Policy") != "frame-ancestors 'self'" {
			t.Errorf("%s lost private headers: %v", target, h)
		}
	}
	w := v.request("GET", "/", "gzip")
	requireCacheControl(t, w, 200, "no-store")
	if w.Body.String() != "index sidecar" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("wrong directory index: %v %q", w.Header(), w.Body)
	}
	for _, target := range []string{"/_headers", "/%5Fheaders", "/./_headers", "/missing"} {
		requireCacheControl(t, v.request("GET", target, "br"), 404, "no-store")
	}
	requireCacheControl(t, v.get(v.app, "/main.js"), 303, "no-store")
}

func TestStaticRulesPublication(t *testing.T) {
	v := newStaticViewer(t, map[string]string{"index.html": "original", "_headers": isolationRules})
	old := v.request("GET", "/", "").Header().Get("ETag")
	badRules := []string{
		"/*\n  broken",
		"/*\n  Set-Cookie: bad=1",
		"/*\n  Access-Control-Allow-Origin: *",
		"/*\n  Cross-Origin-Resource-Policy: cross-origin",
		"/*\n  Content-Encoding: gzip",
		"/*\n  Cache-Control: public\rhidden",
		"  Cache-Control: public",
		"/*",
		"/**\n  Cache-Control: private",
	}
	for _, bad := range badRules {
		upload, digest := v.uploadFiles(t, map[string]string{"index.html": "broken", "_headers": bad})
		_, err := v.holder.Handle(t.Context(), Request{Action: "update", ID: v.app.ID, Kind: KeepKind, UploadID: upload, Digest: digest})
		if err == nil || !strings.Contains(err.Error(), "_headers line") {
			t.Fatalf("update with %q: %v", bad, err)
		}
	}
	v.restart(t)
	w := v.request("GET", "/", "")
	if w.Body.String() != "original" || w.Header().Get("ETag") != old || w.Header().Get("Cross-Origin-Embedder-Policy") != "require-corp" {
		t.Fatalf("failed update replaced live site: %d %v %q", w.Code, w.Header(), w.Body)
	}
	upload, digest := v.uploadFiles(t, map[string]string{"index.html": "modified"})
	_, err := v.holder.Handle(t.Context(), Request{Action: "update", ID: v.app.ID, Kind: KeepKind, UploadID: upload, Digest: digest})
	if err != nil {
		t.Fatal(err)
	}
	w = v.request("GET", "/", "", "If-None-Match", old)
	if w.Body.String() != "modified" || w.Header().Get("ETag") == old || w.Header().Get("Cross-Origin-Embedder-Policy") != "" {
		t.Fatalf("stale revision: %d %v %q", w.Code, w.Header(), w.Body)
	}
}

func TestStaticBrokenRulesRejectCreate(t *testing.T) {
	f := newUnifiedFixture(t)
	upload, digest := f.uploadFiles(t, map[string]string{"_headers": strings.Repeat("#", maxHeadersSize+1)})
	_, err := f.holder.Handle(t.Context(), Request{Action: "create", Kind: kindStatic, UploadID: upload, Digest: digest})
	if err == nil || !strings.Contains(err.Error(), "_headers") {
		t.Fatalf("oversize rules: %v", err)
	}
	if n, err := f.store.CountLiveApps(t.Context()); err != nil || n != 0 {
		t.Fatalf("published %d apps: %v", n, err)
	}
}

func TestStaticAuxiliaryFilesStayInRoot(t *testing.T) {
	v := newStaticViewer(t, map[string]string{"main.js": "safe", "_headers": isolationRules})
	root := v.holder.RuntimeForTest().entryFor(v.app.ID).snapshot.Load().ws.Root
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("/*\n  Cache-Control: max-age=1"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"main.js.br": outside, "main.js.gz": "_headers", "rules": "_headers"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	w := v.request("GET", "/main.js", "br, gzip")
	if w.Body.String() != "safe" || w.Header().Get("Content-Encoding") != "" {
		t.Fatalf("unsafe sidecar: %v %q", w.Header(), w.Body)
	}
	for _, target := range []string{"/rules", "/main.js.br", "/%2e%2e/outside"} {
		requireCacheControl(t, v.request("GET", target, "br"), 404, "no-store")
	}
	rules := filepath.Join(root, "_headers")
	if err := os.Remove(rules); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, rules); err != nil {
		t.Fatal(err)
	}
	v.restart(t)
	requireCacheControl(t, v.request("GET", "/main.js", ""), 503, "no-store")
}

func compressFixture(t *testing.T, body, coding string) string {
	t.Helper()
	var buf bytes.Buffer
	var enc io.WriteCloser
	if coding == "br" {
		enc = brotli.NewWriter(&buf)
	} else {
		enc = gzip.NewWriter(&buf)
	}
	if _, err := io.WriteString(enc, body); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestStaticEncodingNegotiation(t *testing.T) {
	const asset = "/assets/code.wasm"
	raw := strings.Repeat("module", 1000)
	variants := map[string]string{"": raw, "br": compressFixture(t, raw, "br"), "gzip": compressFixture(t, raw, "gzip")}
	v := newStaticViewer(t, map[string]string{
		"_headers": isolationRules, "assets/code.wasm": raw, "assets/code.wasm.br": variants["br"], "assets/code.wasm.gz": variants["gzip"],
		"only.wasm": raw, "only.wasm.gz": variants["gzip"], "missing.wasm.br": variants["br"],
	})
	tags := map[string]string{}
	for _, tc := range []struct{ accept, coding string }{
		{"gzip, deflate, br, zstd", "br"}, {"gzip, deflate, br", "br"},
		{"gzip;q=1.0, br;q=1.0", "br"}, {"identity, gzip, br", "br"},
		{"br;q=0.000, gzip", "gzip"}, {"br, identity;q=0", "br"},
		{"gzip;q=0, identity;q=0, *", "br"}, {"*;q=0, identity;q=1", ""},
		{"br;q=x", ""}, {"br ; q=0", ""}, {"br;q=0.001", "br"},
		{"", ""}, {"br", "br"}, {"gzip", "gzip"}, {"br;q=0.2, gzip;q=0.8", "gzip"},
		{"gzip;q=0, *;q=1", "br"}, {"BR;Q=0, *", "gzip"}, {"br;q=0, gzip;q=0", ""},
		{"br;q=0.5, identity;q=0.9", ""}, {"zstd", ""}, {"*", "br"},
	} {
		w := v.request("GET", asset, tc.accept)
		requireCacheControl(t, w, 200, "private, max-age=31536000, immutable")
		h := w.Header()
		if w.Body.String() != variants[tc.coding] || h.Get("Content-Encoding") != tc.coding || h.Get("Vary") != "Accept-Encoding" || h.Get("Content-Type") != "application/wasm" {
			t.Fatalf("accept %q: %d bytes %v", tc.accept, w.Body.Len(), h)
		}
		tag := h.Get("ETag")
		if prev := tags[tc.coding]; tag == "" || prev != "" && prev != tag {
			t.Fatalf("unstable tag %q for %q, previous %q", tag, tc.coding, prev)
		}
		tags[tc.coding] = tag
	}
	if tags[""] == tags["br"] || tags[""] == tags["gzip"] || tags["br"] == tags["gzip"] {
		t.Fatalf("shared ETags: %v", tags)
	}
	for coding, body := range variants {
		checkStaticVariant(t, v, asset, coding, body, tags[coding])
	}
	if w := v.request("GET", asset, "br;q=0.1", "Accept-Encoding", "gzip"); w.Body.String() != variants["gzip"] {
		t.Fatal("ignored second field line")
	}
	if w := v.request("GET", "/only.wasm", "br, gzip"); w.Body.String() != variants["gzip"] {
		t.Fatal("missing preferred sidecar blocked gzip")
	}
	requireCacheControl(t, v.request("GET", "/missing.wasm", "br"), 404, "no-store")
	requireCacheControl(t, v.request("GET", "/only.wasm", "br, identity;q=0"), 406, "no-store")
	requireCacheControl(t, v.request("GET", asset, "*;q=0"), 406, "no-store")
	requireCacheControl(t, v.request("GET", asset, "identity;q=0"), 406, "no-store")
	if w := v.request("GET", asset, "br", "If-None-Match", tags["gzip"]); w.Code != 200 || w.Body.String() != variants["br"] {
		t.Fatal("validator crossed codings")
	}
}

func checkStaticVariant(t *testing.T, v staticViewer, asset, coding, body, tag string) {
	t.Helper()
	const policy = "private, max-age=31536000, immutable"
	w := v.request("HEAD", asset, coding)
	requireCacheControl(t, w, 200, policy)
	if w.Body.Len() != 0 || w.Header().Get("Content-Length") != strconv.Itoa(len(body)) || w.Header().Get("ETag") != tag || w.Header().Get("Content-Encoding") != coding {
		t.Fatalf("HEAD %q: %v", coding, w.Header())
	}
	modified := w.Header().Get("Last-Modified")
	for key, value := range map[string]string{"If-None-Match": tag, "If-Modified-Since": modified} {
		w = v.request("GET", asset, coding, key, value)
		requireCacheControl(t, w, 304, policy)
		if w.Body.Len() != 0 || w.Header().Get("ETag") != tag || w.Header().Get("Vary") != "Accept-Encoding" || w.Header().Get("Content-Length") != "" {
			t.Fatalf("304 %s: %v", key, w.Header())
		}
	}
	w = v.request("GET", asset, coding, "Range", "bytes=1-4", "If-Range", tag)
	requireCacheControl(t, w, 206, policy)
	if w.Body.String() != body[1:5] || w.Header().Get("Content-Range") != fmt.Sprintf("bytes 1-4/%d", len(body)) || w.Header().Get("Content-Length") != "4" || w.Header().Get("Content-Encoding") != coding {
		t.Fatalf("range %q: %v %q", coding, w.Header(), w.Body)
	}
	w = v.request("GET", asset, coding, "Range", "bytes=1-4", "If-Range", `"stale"`)
	if w.Code != 200 || w.Body.String() != body {
		t.Fatalf("stale If-Range returned %d", w.Code)
	}
	w = v.request("GET", asset, coding, "Range", "bytes=999999-")
	requireCacheControl(t, w, 416, "no-store")
	if w.Header().Get("Content-Encoding") != "" {
		t.Fatal("range error labeled as compressed")
	}
	w = v.request("GET", asset, coding, "If-Match", `"stale"`)
	requireCacheControl(t, w, 412, "no-store")
	if w.Header().Get("Content-Length") != "" || w.Header().Get("Content-Encoding") != "" {
		t.Fatal("412 retained sidecar metadata")
	}
	if coding == "" {
		return
	}
	w = v.request("GET", asset, coding, "Range", "bytes=0-1,4-6")
	if w.Code != 200 || w.Body.String() != body {
		t.Fatal("multi-range response is not a complete compressed representation")
	}
}

func TestStaticRulesFailureOnReload(t *testing.T) {
	v := newStaticViewer(t, map[string]string{"index.html": "page"})
	root := v.holder.RuntimeForTest().entryFor(v.app.ID).snapshot.Load().ws.Root
	legacy := "/*\n  Cache-Control: public, max-age=60\n  X-Content-Type-Options: nosniff\n"
	if err := os.WriteFile(filepath.Join(root, "_headers"), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	v.restart(t)
	w := v.request("GET", "/", "")
	requireCacheControl(t, w, 503, "no-store")
	if strings.Contains(w.Body.String(), "_headers") {
		t.Fatal("configuration detail leaked to viewer")
	}
	inspect := func() Result {
		result, err := v.holder.Handle(t.Context(), Request{Action: "inspect", ID: v.app.ID})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	report := inspect()
	if report.App.Ready || report.Runtime.Phase != phaseFailed {
		t.Fatalf("unexpected state: %+v %+v", report.App, report.Runtime)
	}
	for _, want := range []string{"_headers line 3", "X-Content-Type-Options"} {
		if !strings.Contains(logs.String(), want) || !strings.Contains(report.Runtime.Problem, want) {
			t.Fatalf("missing %q in log %q or inspect %q", want, logs.String(), report.Runtime.Problem)
		}
	}
	upload, digest := v.uploadFiles(t, map[string]string{"index.html": "fixed", "_headers": isolationRules})
	if _, err := v.holder.Handle(t.Context(), Request{Action: "update", ID: v.app.ID, Kind: KeepKind, UploadID: upload, Digest: digest}); err != nil {
		t.Fatal(err)
	}
	report = inspect()
	if !report.App.Ready || report.Runtime.Problem != "" || report.Runtime.Phase != phaseReady || v.request("GET", "/", "").Body.String() != "fixed" {
		t.Fatalf("failed to recover: %+v", report.Runtime)
	}
}
