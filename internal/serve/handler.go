package serve

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shaul/mesh/internal/sockdiag"
)

type directoryPage struct {
	Title   string
	Entries []directoryEntry
}

type directoryEntry struct {
	Name string
	Href string
}

// Handler returns the HTTP handler for service mounted at prefix.
func Handler(service Service, prefix string) (http.Handler, error) {
	normalized, err := normalizeService(service, false)
	if err != nil {
		return nil, err
	}
	if err := validatePrefix(prefix); err != nil {
		return nil, err
	}
	return handlerForNormalizedService(normalized, prefix)
}

func handlerForNormalizedService(service Service, prefix string) (http.Handler, error) {
	var handler http.Handler
	switch service.Kind {
	case Static:
		handler = mountedHandler(prefix, func(w http.ResponseWriter, request *http.Request, relative string) {
			serveStatic(w, request, service.Target, relative, serveOpenedFile)
		})
	case Files:
		handler = mountedHandler(prefix, func(w http.ResponseWriter, request *http.Request, relative string) {
			serveFiles(w, request, service.Target, prefix, relative)
		})
	case Proxy:
		handler = proxyHandler(service.Target, prefix, service.Isolate)
	default:
		return nil, fmt.Errorf("serve: service %q has unsupported kind %q", service.Name, service.Kind)
	}
	if service.Isolate && service.Kind != Proxy {
		// The proxy sets these on the way back instead, so a backend cannot
		// weaken them by sending its own.
		inner := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			setIsolationHeaders(w.Header())
			inner.ServeHTTP(w, request)
		})
	}
	return handler, nil
}

// setIsolationHeaders makes the response a cross-origin isolated context.
// Both values are the strict ones every browser accepts; the gentler
// "credentialless" embedder policy is not implemented by Safari.
func setIsolationHeaders(header http.Header) {
	header.Set("Cross-Origin-Opener-Policy", "same-origin")
	header.Set("Cross-Origin-Embedder-Policy", "require-corp")
}

func validatePrefix(prefix string) error {
	if prefix == "" || !strings.HasPrefix(prefix, "/") || path.Clean(prefix) != prefix || prefix != "/" && strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("serve: mount prefix %q must be a clean absolute path", prefix)
	}
	if strings.ContainsAny(prefix, "%?#\\") || strings.IndexByte(prefix, 0) >= 0 {
		return fmt.Errorf("serve: mount prefix %q contains unsupported characters", prefix)
	}
	return nil
}

func mountedHandler(prefix string, serve func(http.ResponseWriter, *http.Request, string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		relative, ok := relativeRequestPath(request.URL.EscapedPath(), prefix)
		if !ok {
			http.NotFound(w, request)
			return
		}
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		serve(w, request, relative)
	})
}

func relativeRequestPath(escapedPath, prefix string) (string, bool) {
	if prefix == "/" {
		return escapedPath, true
	}
	if escapedPath == prefix {
		return "/", true
	}
	if !strings.HasPrefix(escapedPath, prefix+"/") {
		return "", false
	}
	return strings.TrimPrefix(escapedPath, prefix), true
}

// StaticFile is borrowed for one response. Path includes the directory index
// and preserves literal percent signs after the HTTP path checks.
type StaticFile struct {
	File *os.File
	Info fs.FileInfo
	Path LiteralRootPath
}

// StaticSite serves a site at / with a custom response for each opened file.
func StaticSite(name, root string, respond func(http.ResponseWriter, *http.Request, StaticFile)) (http.Handler, error) {
	site, err := normalizeService(Service{Name: name, Kind: Static, Target: root}, false)
	if err != nil {
		return nil, err
	}
	return mountedHandler("/", func(w http.ResponseWriter, r *http.Request, relative string) {
		serveStatic(w, r, site.Target, relative, respond)
	}), nil
}

func serveStatic(w http.ResponseWriter, request *http.Request, root, relative string, respond func(http.ResponseWriter, *http.Request, StaticFile)) {
	opened, ok := openForHTTP(w, request, root, relative)
	if !ok {
		return
	}
	if opened.Info.IsDir() {
		_ = opened.File.Close()
		if !strings.HasSuffix(request.URL.Path, "/") {
			redirectDirectory(w, request)
			return
		}
		indexRelative := strings.TrimSuffix(relative, "/") + "/index.html"
		opened, ok = openForHTTP(w, request, root, indexRelative)
		if !ok {
			return
		}
	}
	defer opened.File.Close() //nolint:errcheck // the response owns any read failure
	if opened.Info.IsDir() {
		http.NotFound(w, request)
		return
	}
	// A static service is a real website, so it gets no sandbox and no
	// connect-src restriction, either of which would break ordinary pages. What
	// stops a page here from reaching the control socket is the Origin refusal
	// in internal/transport, not a header on this response.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	respond(w, request, opened)
}

func serveFiles(w http.ResponseWriter, request *http.Request, root, prefix, relative string) {
	opened, ok := openForHTTP(w, request, root, relative)
	if !ok {
		return
	}
	defer opened.File.Close() //nolint:errcheck // the response owns any read failure
	if !opened.Info.IsDir() {
		// A files root is a file server, not a site. Anything in it is handed
		// over as a download rather than rendered in this origin, because a
		// served .html would otherwise run with the origin of the host itself.
		w.Header().Set("Content-Disposition", "attachment")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		serveOpenedFile(w, request, opened)
		return
	}
	if !strings.HasSuffix(request.URL.Path, "/") {
		redirectDirectory(w, request)
		return
	}
	entries, err := opened.File.ReadDir(-1)
	if err != nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	page := directoryPage{Title: request.URL.Path, Entries: make([]directoryEntry, 0, len(entries)+1)}
	logicalDirectory := strings.Trim(string(opened.Path), "/")
	if logicalDirectory != "" {
		parent := path.Dir(logicalDirectory)
		if parent == "." {
			parent = ""
		}
		page.Entries = append(page.Entries, directoryEntry{Name: "../", Href: mountedURL(prefix, parent, true)})
	}
	for _, entry := range entries {
		isDirectory := entry.IsDir()
		name := entry.Name()
		if isDirectory {
			name += "/"
		}
		page.Entries = append(page.Entries, directoryEntry{
			Name: name,
			Href: mountedURL(prefix, path.Join(logicalDirectory, entry.Name()), isDirectory),
		})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if request.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	renderDirectory(w, page)
}

func openForHTTP(w http.ResponseWriter, request *http.Request, root, relative string) (StaticFile, bool) {
	literal, err := decodeHTTPPath(relative)
	var file *os.File
	var info fs.FileInfo
	if err == nil {
		file, info, err = literal.Open(root)
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrRootUnavailable):
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		case errors.Is(err, ErrInvalidPath):
			http.Error(w, "bad path", http.StatusBadRequest)
		default:
			http.NotFound(w, request)
		}
		return StaticFile{}, false
	}
	return StaticFile{File: file, Info: info, Path: literal}, true
}

func serveOpenedFile(w http.ResponseWriter, request *http.Request, opened StaticFile) {
	http.ServeContent(w, request, opened.Info.Name(), opened.Info.ModTime(), opened.File)
}

func redirectDirectory(w http.ResponseWriter, request *http.Request) {
	target := "/" + strings.TrimLeft(request.URL.EscapedPath(), "/")
	if !strings.HasSuffix(target, "/") {
		target += "/"
	}
	if request.URL.RawQuery != "" {
		target += "?" + request.URL.RawQuery
	}
	http.Redirect(w, request, target, http.StatusPermanentRedirect) //nolint:gosec // target is forced to one leading slash; the scheme-relative regression is tested
}

func mountedURL(prefix, logicalPath string, directory bool) string {
	parts := strings.Split(strings.Trim(logicalPath, "/"), "/")
	escaped := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			escaped = append(escaped, url.PathEscape(part))
		}
	}
	result := prefix
	if result != "/" {
		result += "/"
	}
	result += strings.Join(escaped, "/")
	if directory && !strings.HasSuffix(result, "/") {
		result += "/"
	}
	if result == "" {
		return "/"
	}
	return result
}

const upstreamSchemeHTTP = "http"

func proxyHandler(port, prefix string, isolate bool) http.Handler {
	target := &url.URL{Scheme: upstreamSchemeHTTP, Host: upstreamAddress(port)}
	proxy := buildReverseProxy(target, prefix, isolate, nil)
	return wrapProxyPrefix(prefix, func(w http.ResponseWriter, proxied *http.Request) {
		proxy.ServeHTTP(w, proxied)
	})
}

type attributedTransportKey struct {
	addr     netip.AddrPort
	identity uint64
}

type attributedTransportPool struct {
	mu    sync.Mutex
	items map[attributedTransportKey]*http.Transport
}

func newAttributedTransportPool() *attributedTransportPool {
	return &attributedTransportPool{items: make(map[attributedTransportKey]*http.Transport)}
}

func (p *attributedTransportPool) forListener(listener sockdiag.AttributedListener) *http.Transport {
	key := attributedTransportKey{addr: listener.Address, identity: listener.Identity}
	p.mu.Lock()
	defer p.mu.Unlock()
	if tr := p.items[key]; tr != nil {
		return tr
	}
	for existingKey, existing := range p.items {
		if existingKey.addr == listener.Address && existingKey.identity != listener.Identity {
			existing.CloseIdleConnections()
			delete(p.items, existingKey)
		}
	}
	pinnedAddr := listener.Address.String()
	dialer := &net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", pinnedAddr)
		},
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	p.items[key] = tr
	return tr
}

func (p *attributedTransportPool) dropPort(port uint16) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, tr := range p.items {
		if key.addr.Port() == port {
			tr.CloseIdleConnections()
			delete(p.items, key)
		}
	}
}

// NewVerifiedProxyHandler builds an HTTP proxy handler for a managed route
// whose upstream transport and connection reuse are bound to the verified
// loopback sockdiag.AttributedListener identity returned by resolve.
func NewVerifiedProxyHandler(
	routeName string,
	port uint16,
	prefix string,
	isolate bool,
	resolve func(context.Context, string, uint16) (sockdiag.AttributedListener, bool, error),
) (http.Handler, error) {
	if err := validatePrefix(prefix); err != nil {
		return nil, err
	}
	return verifiedProxyHandler(routeName, port, prefix, isolate, resolve, newAttributedTransportPool()), nil
}

func verifiedProxyHandler(
	routeName string,
	port uint16,
	prefix string,
	isolate bool,
	resolve func(context.Context, string, uint16) (sockdiag.AttributedListener, bool, error),
	pool *attributedTransportPool,
) http.Handler {
	fallback := buildReverseProxy(&url.URL{Scheme: upstreamSchemeHTTP, Host: upstreamAddress(strconv.Itoa(int(port)))}, prefix, isolate, nil)
	return wrapProxyPrefix(prefix, func(w http.ResponseWriter, proxied *http.Request) {
		listener, attributed, err := resolve(proxied.Context(), routeName, port)
		if !attributed {
			fallback.ServeHTTP(w, proxied)
			return
		}
		if err != nil || !validAttributedLoopback(listener, port) {
			pool.dropPort(port)
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		target := &url.URL{Scheme: upstreamSchemeHTTP, Host: listener.Address.String()}
		proxy := buildReverseProxy(target, prefix, isolate, pool.forListener(listener))
		proxy.ServeHTTP(w, proxied)
	})
}

func validAttributedLoopback(listener sockdiag.AttributedListener, port uint16) bool {
	if !listener.Own || listener.Identity == 0 || !listener.Address.IsValid() || listener.Address.Port() != port {
		return false
	}
	ip := listener.Address.Addr().Unmap()
	return ip == netip.MustParseAddr("127.0.0.1") || ip == netip.IPv6Loopback()
}

func buildReverseProxy(target *url.URL, prefix string, isolate bool, transport http.RoundTripper) *httputil.ReverseProxy {
	var modifyResponse func(*http.Response) error
	if isolate {
		modifyResponse = func(response *http.Response) error {
			setIsolationHeaders(response.Header)
			return nil
		}
	}
	return &httputil.ReverseProxy{
		Transport:      transport,
		ModifyResponse: modifyResponse,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
			request.Out.Host = request.In.Host
			removeForwardedHeaders(request.Out.Header)

			request.SetXForwarded()
			request.Out.Header.Set("X-Forwarded-Prefix", prefix)
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
	}
}

func wrapProxyPrefix(prefix string, serve func(http.ResponseWriter, *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		// A request for the bare mount point gets the trailing slash first,
		// exactly as a static directory does. Otherwise the backend answers a
		// page whose relative URLs resolve one level above the mount, and
		// every app would need to learn the prefix to survive that.
		if prefix != "/" && request.URL.EscapedPath() == prefix {
			redirectDirectory(w, request)
			return
		}
		relative, ok := relativeRequestPath(request.URL.EscapedPath(), prefix)
		if !ok {
			http.NotFound(w, request)
			return
		}
		decoded, err := url.PathUnescape(relative)
		if err != nil || strings.IndexByte(decoded, 0) >= 0 {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		proxied := request.Clone(request.Context())
		proxied.URL.Path = decoded
		proxied.URL.RawPath = relative
		serve(w, proxied)
	})
}

func removeForwardedHeaders(header http.Header) {
	header.Del("Forwarded")
	header.Del("X-Forwarded-For")
	header.Del("X-Forwarded-Host")
	header.Del("X-Forwarded-Proto")
	header.Del("X-Forwarded-Port")
	header.Del("X-Real-IP")
}
