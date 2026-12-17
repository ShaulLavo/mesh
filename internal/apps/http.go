package apps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/webauth"
)

const (
	returnQueryKey  = "return"
	maxAppBodyBytes = MaxArchive
)

type networkOwnersKey struct{}

var netDialer = net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}

type upstreamKey struct {
	addr     netip.AddrPort
	identity uint64
}

type upstreamPool struct {
	mu    sync.Mutex
	items map[upstreamKey]*http.Transport
}

func newUpstreamPool() *upstreamPool {
	return &upstreamPool{items: make(map[upstreamKey]*http.Transport)}
}

func (p *upstreamPool) forListener(listener sockdiag.AttributedListener) *http.Transport {
	key := upstreamKey{addr: listener.Address, identity: listener.Identity}
	p.mu.Lock()
	defer p.mu.Unlock()
	if tr := p.items[key]; tr != nil {
		return tr
	}
	// Drop any stale pooled connections for the same address with a different socket identity.
	for existingKey, existing := range p.items {
		if existingKey.addr == listener.Address && existingKey.identity != listener.Identity {
			existing.CloseIdleConnections()
			delete(p.items, existingKey)
		}
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           netDialer.DialContext,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	p.items[key] = tr
	return tr
}

func (p *upstreamPool) drop(listener sockdiag.AttributedListener) {
	key := upstreamKey{addr: listener.Address, identity: listener.Identity}
	p.mu.Lock()
	defer p.mu.Unlock()
	if tr := p.items[key]; tr != nil {
		tr.CloseIdleConnections()
		delete(p.items, key)
	}
}

func (p *upstreamPool) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, tr := range p.items {
		tr.CloseIdleConnections()
		delete(p.items, key)
	}
}

func (r *Runtime) authenticateNetwork(req *http.Request) *http.Request {
	if r.cfg.ClientIP == nil || r.cfg.NetworkOwners == nil {
		return req
	}
	ip := r.cfg.ClientIP(req)
	if !ip.IsValid() {
		return req
	}
	owners, err := r.cfg.NetworkOwners(req.Context(), ip)
	if err != nil || len(owners) == 0 {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), networkOwnersKey{}, owners))
}

func networkOwns(req *http.Request, owner string) bool {
	owners, _ := req.Context().Value(networkOwnersKey{}).([]string)
	for _, item := range owners {
		if item == owner {
			return true
		}
	}
	return false
}

func (r *Runtime) browser(req *http.Request) (webauth.Session, error) {
	session, err := r.auth.Browser(req.Context(), req)
	if err == nil {
		return session, nil
	}
	owners, _ := req.Context().Value(networkOwnersKey{}).([]string)
	if len(owners) == 0 {
		return webauth.Session{}, fmt.Errorf("app: authenticate browser: %w", err)
	}
	return webauth.Session{Owners: owners}, nil
}

func (r *Runtime) serveHost(w http.ResponseWriter, req *http.Request, name string) bool {
	req = r.authenticateNetwork(req)
	label, _, accepted := domainpolicy.Label(name, false)
	if !accepted {
		return false
	}
	if label == managementLabel {
		r.management(w, req)
		return true
	}
	if !ValidID(label) {
		return false
	}
	return r.serveAppHost(w, req, name, label)
}

func (r *Runtime) serveAppHost(w http.ResponseWriter, req *http.Request, name, id string) bool {
	if ticket := req.URL.Query().Get("mesh_view"); ticket != "" && r.auth.CheckView(req.Context(), req, ticket, id) != nil {
		r.refuseView(w, req, id)
		return true
	}
	if req.URL.Path == "/.mesh-app/view-start" && req.Method == http.MethodGet {
		r.handleViewStart(w, req, name, id)
		return true
	}
	snap, ok := r.activeAppSnapshot(id)
	if !ok {
		r.refuseView(w, req, id)
		return true
	}
	setPrivateAppHeaders(w)
	if ticket := req.URL.Query().Get("mesh_view"); ticket != "" {
		r.consumeViewTicket(w, req, id, ticket)
		return true
	}
	if !r.appViewerAuthorized(req, id, snap.record.Owner) {
		r.refuseView(w, req, id)
		return true
	}
	return r.serveAuthorizedApp(w, req, name, id, snap)
}

func (r *Runtime) activeAppSnapshot(id string) (*appSnapshot, bool) {
	entry := r.entryFor(id)
	if entry == nil {
		return nil, false
	}
	snap := entry.snapshot.Load()
	if snap == nil || snap.record.Status != statusActive {
		return nil, false
	}
	return snap, true
}

func (r *Runtime) serveAuthorizedApp(w http.ResponseWriter, req *http.Request, name, id string, snap *appSnapshot) bool {
	if strings.HasPrefix(req.URL.Path, "/.mesh-app/") {
		http.NotFound(w, req)
		return true
	}
	if !snap.record.Ready {
		http.Error(w, "App is starting.", http.StatusServiceUnavailable)
		return true
	}
	if req.ContentLength > maxAppBodyBytes {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return true
	}
	req.Body = http.MaxBytesReader(w, req.Body, maxAppBodyBytes)
	releaseCap, err := r.acquireCapacity(req, snap.record)
	if err != nil {
		if errors.Is(err, ErrCapacity) {
			w.Header().Set("Retry-After", "1")
		}
		http.Error(w, "app busy", http.StatusServiceUnavailable)
		return true
	}
	defer releaseCap()

	entry, snap, admitted, release, err := r.admit(req, id)
	if err != nil {
		writeAdmitError(w, err)
		return true
	}
	defer release()

	if snap.record.Kind == kindStatic {
		r.serveStaticApp(w, admitted, snap)
		return true
	}
	r.serveProxyApp(w, admitted, entry, snap, name)
	return true
}

func writeAdmitError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrUnavailable) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "app service temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "App access changed. Open it again from Mesh.", http.StatusForbidden)
}

func setPrivateAppHeaders(w http.ResponseWriter) {
	w.Header().Set(cacheControlHeader, cacheNoStore)
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
}

func (r *Runtime) handleViewStart(w http.ResponseWriter, req *http.Request, name, id string) {
	w.Header().Set(cacheControlHeader, cacheNoStore)
	w.Header().Set("Referrer-Policy", "no-referrer")
	destination := appReturn(req, id, req.URL.Query().Get(returnQueryKey))
	target, _ := url.Parse(destination)
	if target.Host != name {
		http.Error(w, "Open the view link on its app host", http.StatusBadRequest)
		return
	}
	manager, _ := url.Parse(viewManagerOrigin(req))
	if !r.viewHostReady(target.Host) || !r.viewHostReady(manager.Host) {
		http.Error(w, "Install the deployment certificate to open a private view", http.StatusServiceUnavailable)
		return
	}
	nonceHash, err := r.auth.BeginView(w)
	if err != nil {
		http.Error(w, "Cannot start private view", http.StatusServiceUnavailable)
		return
	}
	query := url.Values{"id": {id}, "view_nonce": {nonceHash}, returnQueryKey: {destination}}
	http.Redirect(w, req, viewManagerOrigin(req)+"/view?"+query.Encode(), http.StatusSeeOther) //nolint:gosec // managementOrigin selects only configured domains; query values are escaped.
}

func (r *Runtime) consumeViewTicket(w http.ResponseWriter, req *http.Request, id, ticket string) {
	if err := r.auth.ConsumeView(req.Context(), w, req, ticket, id); err != nil {
		http.Error(w, "View link expired. Open it again from Mesh.", http.StatusForbidden)
		return
	}
	clean := req.URL.Query()
	clean.Del("mesh_view")
	req.URL.RawQuery = clean.Encode()
	http.Redirect(w, req, appReturn(req, id, appOrigin(req, id)+req.URL.RequestURI()), http.StatusSeeOther) //nolint:gosec // appReturn fixes this consumed ticket redirect to the app host.
}

func (r *Runtime) appViewerAuthorized(req *http.Request, id, owner string) bool {
	if !serve.AmbientOwnerAllowed(req, appOrigin(req, id), serve.RequireWebSocketOrigin) {
		return false
	}
	if networkOwns(req, owner) {
		return true
	}
	viewer, err := r.auth.ViewSession(req.Context(), req, id)
	return err == nil && viewer.Owner == owner
}

func (r *Runtime) serveStaticApp(w http.ResponseWriter, req *http.Request, snap *appSnapshot) {
	handler := snap.staticHandler
	if handler == nil && snap.ws.Root != "" {
		handler = staticAppHandler(snap.record.ID, snap.ws.Root)
	}
	if handler == nil {
		http.Error(w, "App files unavailable.", http.StatusServiceUnavailable)
		return
	}
	cloned := req.Clone(req.Context())
	stripRequestCookies(cloned)
	handler.ServeHTTP(w, cloned)
}

func (r *Runtime) serveProxyApp(w http.ResponseWriter, req *http.Request, entry *appEntry, snap *appSnapshot, host string) {
	reqCtx := req.Context()
	upstream, err := r.resolveVerifiedUpstream(reqCtx, entry, snap)
	if err != nil {
		http.Error(w, "App server is unavailable.", http.StatusServiceUnavailable)
		return
	}
	target := &url.URL{Scheme: "http", Host: upstream.Address.String()}
	proxy := &httputil.ReverseProxy{
		Transport:      r.transports.forListener(upstream),
		Rewrite:        r.buildProxyRewrite(req, target, host),
		ModifyResponse: r.buildProxyModifyResponse(reqCtx, entry, snap.record, r.cfg.Now()), //nolint:bodyclose // ReverseProxy owns closing response.Body
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			setPrivateAppHeaders(w)
			http.Error(w, "App server is unavailable.", http.StatusServiceUnavailable)
		},
	}
	// ReverseProxy appends upstream headers to these, so modifyProxyResponse
	// must be the only writer for a final response. ErrorHandler restores them.
	w.Header().Del(cacheControlHeader)
	w.Header().Del("Cross-Origin-Resource-Policy")
	w.Header().Del("X-Frame-Options")
	w.Header().Del("Content-Security-Policy")
	proxy.ServeHTTP(w, req)
}

func (r *Runtime) buildProxyRewrite(req *http.Request, target *url.URL, host string) func(*httputil.ProxyRequest) {
	return func(out *httputil.ProxyRequest) {
		out.SetURL(target)
		out.Out.URL.RawQuery = req.URL.RawQuery
		out.Out.Host = host
		stripRequestCookies(out.Out)
		out.Out.Header.Set("X-Forwarded-Proto", "https")
		out.Out.Header.Set("X-Forwarded-Host", host)
		out.Out.Header.Del("Forwarded")
		out.Out.Header.Del("X-Forwarded-For")
		out.Out.Header.Del("X-Real-IP")
		if r.cfg.ClientIP == nil {
			out.Out.Header["X-Forwarded-For"] = nil
			return
		}
		if ip := r.cfg.ClientIP(req); ip.IsValid() {
			out.Out.Header.Set("X-Forwarded-For", ip.String())
			out.Out.Header.Set("X-Real-IP", ip.String())
		}
	}
}

func (r *Runtime) buildProxyModifyResponse(ctx context.Context, entry *appEntry, rec Record, started time.Time) func(*http.Response) error {
	return func(response *http.Response) error {
		return r.modifyProxyResponse(ctx, entry, rec, started, response)
	}
}

func (r *Runtime) modifyProxyResponse(ctx context.Context, entry *appEntry, rec Record, started time.Time, response *http.Response) error {
	stripCookies(response.Header)
	setPrivateCachePolicy(response)
	response.Header.Set("Cross-Origin-Resource-Policy", "same-origin")
	response.Header.Add("Content-Security-Policy", "frame-ancestors 'self'")
	if !strings.EqualFold(strings.TrimSpace(response.Header.Get("X-Frame-Options")), "DENY") {
		response.Header.Set("X-Frame-Options", "SAMEORIGIN")
	}
	if response.StatusCode == http.StatusSwitchingProtocols {
		r.attachUpgradeStream(ctx, entry, rec, response)
		return nil
	}
	response.Body = &activityBody{
		ReadCloser: response.Body,
		now:        r.cfg.Now,
		last:       started,
		touch:      func() { r.touchActivityIfActive(ctx, entry, rec) },
	}
	return nil
}

func (r *Runtime) attachUpgradeStream(ctx context.Context, entry *appEntry, rec Record, response *http.Response) {
	rw, ok := response.Body.(io.ReadWriteCloser)
	if !ok {
		return
	}
	stream := r.watchStream(entry, rec, rw)
	response.Body = stream
	context.AfterFunc(ctx, func() { _ = stream.Close() })
}

func (r *Runtime) touchActivityIfActive(ctx context.Context, entry *appEntry, rec Record) {
	if ctx.Err() == nil {
		r.recordActivity(ctx, entry, rec, r.cfg.Now())
	}
}

func (r *Runtime) resolveVerifiedUpstream(ctx context.Context, entry *appEntry, snap *appSnapshot) (sockdiag.AttributedListener, error) {
	routeKey := serverRouteKey(snap.record.ID, snap.ws)
	if snap.upstream.Address.IsValid() && loopbackUpstream(snap.upstream.Address) {
		if r.cfg.Workers == nil {
			return snap.upstream, nil
		}
		verified, err := r.cfg.Workers.VerifyServer(ctx, routeKey, snap.ws.Port)
		if err != nil {
			r.transports.drop(snap.upstream)
			return sockdiag.AttributedListener{}, fmt.Errorf("app: verify server listener: %w", err)
		}
		if verified.Address != snap.upstream.Address || verified.Identity != snap.upstream.Identity {
			r.transports.drop(snap.upstream)
			r.updateSnapshotUpstream(entry, snap.record.Generation, verified)
		}
		return verified, nil
	}
	if r.cfg.Workers == nil {
		return sockdiag.AttributedListener{}, errors.New("app: managed workers not configured")
	}
	verified, err := r.cfg.Workers.VerifyServer(ctx, routeKey, snap.ws.Port)
	if err != nil || !loopbackUpstream(verified.Address) {
		return sockdiag.AttributedListener{}, errors.New("app: server listener not verified")
	}
	r.updateSnapshotUpstream(entry, snap.record.Generation, verified)
	return verified, nil
}

func (r *Runtime) updateSnapshotUpstream(entry *appEntry, gen uint64, upstream sockdiag.AttributedListener) {
	for {
		old := entry.snapshot.Load()
		if old == nil || old.record.Generation != gen {
			return
		}
		copied := *old
		copied.upstream = upstream
		if entry.snapshot.CompareAndSwap(old, &copied) {
			return
		}
	}
}

func (r *Runtime) refuseView(w http.ResponseWriter, req *http.Request, id string) {
	setPrivateAppHeaders(w)
	if req.URL.Query().Get("mesh_view") != "" {
		http.Error(w, "View link expired. Open it again from Mesh.", http.StatusForbidden)
		return
	}
	origin := req.Header.Get("Origin")
	legacy := (req.Method == http.MethodGet || req.Method == http.MethodHead) && origin == "" &&
		req.Header.Get("Sec-Fetch-Site") == "" && req.Header.Get("Sec-Fetch-Mode") == "" && req.Header.Get("Sec-Fetch-Dest") == "" &&
		!strings.EqualFold(req.Header.Get("Upgrade"), "websocket")
	if (origin == "" || origin == appOrigin(req, id)) && (serve.TopLevelNavigation(req) || legacy) {
		http.Redirect(w, req, managementOrigin(req)+"/view?id="+id, http.StatusSeeOther) //nolint:gosec // managementOrigin selects only configured domains; id is validated.
		return
	}
	http.Error(w, "App is private. Open it from Mesh.", http.StatusForbidden)
}

func (r *Runtime) management(w http.ResponseWriter, req *http.Request) {
	switch req.URL.Path {
	case "/", "/pair", "/pair/status", "/action", "/view", "/download", "/confirm":
	default:
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	if req.URL.Path == "/pair/status" {
		r.pairStatus(w, req)
		return
	}
	if req.URL.Path == "/pair" {
		r.pairPage(w, req)
		return
	}
	if _, cookieErr := req.Cookie(webauth.PairCookie); cookieErr == nil {
		if _, promoteErr := r.auth.Promote(req.Context(), w, req); promoteErr == nil {
			http.Redirect(w, req, managementOrigin(req)+managementReturn(req), http.StatusSeeOther) //nolint:gosec // managementOrigin is configured; managementReturn permits only fixed local paths.
			return
		}
	}
	session, err := r.browser(req)
	if err != nil {
		r.renderUnpaired(w, req)
		return
	}
	if req.URL.Path == "/action" {
		r.mutate(w, req)
		return
	}
	if id := req.URL.Query().Get("id"); id != "" {
		r.managementAppRoute(w, req, session, id)
		return
	}
	if req.URL.Path != "/" || req.Method != http.MethodGet {
		http.NotFound(w, req)
		return
	}
	apps := r.visibleAppsFor(session)
	host, _ := serve.CanonicalHost(req.Host)
	_, domain, _ := domainpolicy.Label(host, false)
	render(w, pageData{Apps: apps, Domain: domain})
}

func (r *Runtime) renderUnpaired(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Pair your browser first", http.StatusUnauthorized)
		return
	}
	pair, pairErr := r.auth.Pending(req.Context(), req)
	if pairErr == nil {
		render(w, pageData{Code: pair.Code, Return: managementReturn(req), PairLifetimeMS: max(0, pair.ExpiresAt.Sub(r.cfg.Now()).Milliseconds())})
		return
	}
	render(w, pageData{PairStart: true, Return: managementReturn(req)})
}

func (r *Runtime) visibleAppsFor(session webauth.Session) []Record {
	m := r.entryMap.Load()
	apps := make([]Record, 0)
	if m != nil {
		for _, entry := range *m {
			snap := entry.snapshot.Load()
			if snap != nil && session.Owns(snap.record.Owner) {
				apps = append(apps, snap.record)
			}
		}
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].ID < apps[j].ID })
	return apps
}

func (r *Runtime) managementAppRoute(w http.ResponseWriter, req *http.Request, session webauth.Session, id string) {
	entry := r.entryFor(id)
	if entry == nil {
		http.NotFound(w, req)
		return
	}
	snap := entry.snapshot.Load()
	if snap == nil || !session.Owns(snap.record.Owner) {
		http.NotFound(w, req)
		return
	}
	switch req.URL.Path {
	case "/download":
		if req.Method != http.MethodGet {
			http.NotFound(w, req)
			return
		}
		if !downloadAllowed(req) {
			http.Error(w, "Owner authorization required", http.StatusForbidden)
			return
		}
		r.downloadSource(w, req, snap)
	case "/view":
		r.managementView(w, req, snap.record)
	case "/confirm":
		r.managementConfirm(w, req, session, snap.record)
	default:
		http.NotFound(w, req)
	}
}

func (r *Runtime) managementView(w http.ResponseWriter, req *http.Request, app Record) {
	if app.Status != statusActive {
		http.Error(w, "App expired", http.StatusGone)
		return
	}
	destination := appReturn(req, app.ID, req.URL.Query().Get(returnQueryKey))
	if networkOwns(req, app.Owner) {
		http.Redirect(w, req, destination, http.StatusSeeOther) //nolint:gosec // appReturn fixes the destination to this app host.
		return
	}
	target, _ := url.Parse(destination)
	managerHost, _ := serve.CanonicalHost(req.Host)
	if !r.viewHostReady(target.Host) || !r.viewHostReady(managerHost) {
		http.Error(w, "Install the deployment certificate to open a private view", http.StatusServiceUnavailable)
		return
	}
	nonceHash := req.URL.Query().Get("view_nonce")
	if nonceHash == "" {
		challenge := target.Scheme + "://" + target.Host + "/.mesh-app/view-start?" + url.Values{returnQueryKey: {destination}, "manager_domain": {managementOrigin(req)}}.Encode()
		http.Redirect(w, req, challenge, http.StatusSeeOther) //nolint:gosec // URL uses validated app ID and configured domain.
		return
	}
	ticket, err := r.auth.IssueView(req.Context(), req, app.Owner, app.ID, nonceHash)
	if err != nil {
		http.Error(w, "Cannot issue private view", http.StatusForbidden)
		return
	}
	query := target.Query()
	query.Set("mesh_view", ticket)
	target.RawQuery = query.Encode()
	http.Redirect(w, req, target.String(), http.StatusSeeOther) //nolint:gosec // appReturn fixes the host; URL.Query escapes the view ticket.
}

func (r *Runtime) managementConfirm(w http.ResponseWriter, req *http.Request, session webauth.Session, app Record) {
	action := req.URL.Query().Get("action")
	if action != actionDelete && action != actionRenew {
		http.NotFound(w, req)
		return
	}
	policy := strings.Replace(w.Header().Get("Content-Security-Policy"), "form-action 'self'", "form-action 'self' "+appOrigin(req, app.ID), 1)
	w.Header().Set("Content-Security-Policy", policy)
	render(w, pageData{
		Confirm: action,
		App:     app,
		CSRF:    session.CSRF,
		URL:     appOrigin(req, app.ID),
		Return:  appReturn(req, app.ID, req.URL.Query().Get(returnQueryKey)),
	})
}

func (r *Runtime) downloadSource(w http.ResponseWriter, req *http.Request, snap *appSnapshot) {
	if snap.record.Status != statusActive {
		http.Error(w, "App expired", http.StatusGone)
		return
	}
	if snap.ws.Root == "" {
		http.Error(w, "Download unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+snap.record.ID+`.tar.gz"`)
	w.Header().Set(cacheControlHeader, cacheNoStore)
	_, _ = Pack(req.Context(), snap.ws.Root, w, snap.ws.MaxBytes)
}

func (r *Runtime) pairPage(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if req.Method == http.MethodPost {
		r.startPairing(w, req)
		return
	}
	destination := pairingReturn(req.URL.Query().Get(returnQueryKey))
	if _, err := r.auth.Promote(req.Context(), w, req); err == nil {
		http.Redirect(w, req, managementOrigin(req)+destination, http.StatusSeeOther) //nolint:gosec // pairingReturn permits only local paths on this fixed management origin.
		return
	}
	pair, err := r.auth.Pending(req.Context(), req)
	if err != nil {
		render(w, pageData{PairStart: true, Return: destination})
		return
	}
	render(w, pageData{Code: pair.Code, Return: destination, PairLifetimeMS: max(0, pair.ExpiresAt.Sub(r.cfg.Now()).Milliseconds())})
}

func (r *Runtime) startPairing(w http.ResponseWriter, req *http.Request) {
	if req.Header.Get("Origin") != managementOrigin(req) {
		http.Error(w, "Start pairing from Mesh", http.StatusForbidden)
		return
	}
	req.Body = http.MaxBytesReader(w, req.Body, 8192)
	if err := req.ParseForm(); err != nil {
		http.Error(w, "Invalid pairing request", http.StatusBadRequest)
		return
	}
	destination := pairingReturn(req.PostForm.Get(returnQueryKey))
	var ip netip.Addr
	if r.cfg.ClientIP != nil {
		ip = r.cfg.ClientIP(req)
	} else if address, parseErr := netip.ParseAddrPort(req.RemoteAddr); parseErr == nil {
		ip = address.Addr()
	}
	pair, err := r.auth.Begin(req.Context(), w, req, ip)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			http.Error(w, "Pairing temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "Pairing unavailable. Try again in a minute.", http.StatusTooManyRequests)
		return
	}
	render(w, pageData{Code: pair.Code, Return: destination, PairLifetimeMS: max(0, pair.ExpiresAt.Sub(r.cfg.Now()).Milliseconds())})
}

func (r *Runtime) pairStatus(w http.ResponseWriter, req *http.Request) {
	w.Header().Set(cacheControlHeader, cacheNoStore)
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, err := r.auth.Promote(req.Context(), w, req)
	if err == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	if errors.Is(err, webauth.ErrApprovalPending) {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if errors.Is(err, webauth.ErrPairing) {
		http.Error(w, "Pairing expired. Start again.", http.StatusGone)
		return
	}
	http.Error(w, "Approval check unavailable", http.StatusServiceUnavailable)
}

func (r *Runtime) mutate(w http.ResponseWriter, req *http.Request) {
	session, err := r.browser(req)
	if err == nil {
		err = webauth.ValidateSessionMutation(req, managementOrigin(req), session)
	}
	if err != nil {
		http.Error(w, "Owner authorization required", http.StatusForbidden)
		return
	}
	if req.Header.Get("Sec-Fetch-Dest") == "iframe" {
		http.Error(w, "Open owner controls in their own tab", http.StatusForbidden)
		return
	}
	id := req.FormValue("id")
	action := req.FormValue("action")
	if action != actionDelete && action != actionRenew {
		http.Error(w, "Invalid action", http.StatusBadRequest)
		return
	}
	if action == actionDelete && req.PostForm.Get("confirmation") != id {
		http.Error(w, "Type the app ID to confirm this change", http.StatusBadRequest)
		return
	}
	entry := r.entryFor(id)
	if entry == nil {
		http.NotFound(w, req)
		return
	}
	snap := entry.snapshot.Load()
	if snap == nil || !session.Owns(snap.record.Owner) {
		http.NotFound(w, req)
		return
	}
	if _, err := r.handle(req.Context(), Request{Action: action, ID: id}); err != nil {
		if errors.Is(err, storage.ErrAppAmbiguousCommit) || errors.Is(err, ErrUnavailable) {
			w.Header().Set("Retry-After", "1")
		}
		http.Error(w, "Change failed", http.StatusServiceUnavailable)
		return
	}
	destination := "/view?" + url.Values{"id": {id}, returnQueryKey: {appReturn(req, id, req.PostForm.Get(returnQueryKey))}}.Encode()
	if action == actionDelete {
		destination = "/"
	}
	http.Redirect(w, req, destination, http.StatusSeeOther)
}

func (r *Runtime) acquireCapacity(req *http.Request, app Record) (func(), error) {
	release, err := r.tryAcquire(req, app.Owner)
	if !errors.Is(err, ErrCapacity) {
		return release, err
	}
	if app.Kind != kindStatic || (req.Method != http.MethodGet && req.Method != http.MethodHead) || req.ContentLength != 0 || req.Header.Get("Upgrade") != "" {
		return nil, err
	}
	select {
	case r.capacityWaiters <- struct{}{}:
	default:
		return nil, ErrCapacity
	}
	defer func() { <-r.capacityWaiters }()
	waitCtx, cancel := context.WithTimeout(req.Context(), capacityWaitTimeout)
	defer cancel()
	ticker := time.NewTicker(capacityRetryInterval)
	defer ticker.Stop()
	for waitCtx.Err() == nil {
		select {
		case <-waitCtx.Done():
			return r.capacityWaitError(req)
		case <-ticker.C:
		}
		release, err = r.tryAcquire(req, app.Owner)
		if !errors.Is(err, ErrCapacity) {
			return release, err
		}
	}
	return r.capacityWaitError(req)
}

func (r *Runtime) capacityWaitError(req *http.Request) (func(), error) {
	if err := req.Context().Err(); err != nil {
		return nil, fmt.Errorf("app: wait for request capacity: %w", err)
	}
	return nil, ErrCapacity
}

func (r *Runtime) tryAcquire(req *http.Request, owner string) (func(), error) {
	if err := req.Context().Err(); err != nil {
		return nil, fmt.Errorf("app: acquire request capacity: %w", err)
	}
	var release func()
	var err error
	if r.cfg.Acquire != nil {
		release, err = r.cfg.Acquire(req, owner)
	} else {
		select {
		case r.slots <- struct{}{}:
		default:
			return nil, ErrCapacity
		}
		release = sync.OnceFunc(func() { <-r.slots })
	}
	if err != nil {
		return nil, err
	}
	if err := req.Context().Err(); err != nil {
		release()
		return nil, fmt.Errorf("app: request canceled after acquiring capacity: %w", err)
	}
	return release, nil
}

type activityBody struct {
	io.ReadCloser
	now   func() time.Time
	touch func()
	last  time.Time
}

func (b *activityBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.now().Sub(b.last) > time.Second {
		b.touch()
		b.last = b.now()
	}
	return n, err
}

type wsActivity struct {
	header     [14]byte
	used, need int
	remaining  uint64
	data       bool
}

func (p *wsActivity) feed(b []byte) bool {
	active := false
	for len(b) > 0 {
		if p.remaining > 0 {
			take := min(uint64(len(b)), p.remaining)
			if p.data && take > 0 {
				active = true
			}
			p.remaining -= take
			b = b[take:]
			if p.remaining == 0 {
				p.used = 0
				p.need = 0
			}
			continue
		}
		if p.need == 0 {
			p.need = 2
		}
		take := min(p.need-p.used, len(b))
		copy(p.header[p.used:], b[:take])
		p.used += take
		b = b[take:]
		if p.used < p.need {
			continue
		}
		if p.need == 2 && !p.advanceHeader() {
			continue
		}
		p.decodeFrame()
	}
	return active
}

func (p *wsActivity) advanceHeader() bool {
	length := int(p.header[1] & 127)
	extra := 0
	if length == 126 {
		extra = 2
	}
	if length == 127 {
		extra = 8
	}
	mask := 0
	if p.header[1]&128 != 0 {
		mask = 4
	}
	p.need = 2 + extra + mask
	return p.used >= p.need
}

func (p *wsActivity) decodeFrame() {
	length := uint64(p.header[1] & 127)
	if length == 126 {
		length = uint64(p.header[2])<<8 | uint64(p.header[3])
	}
	if length == 127 {
		length = 0
		for _, v := range p.header[2:10] {
			length = length<<8 | uint64(v)
		}
	}
	opcode := p.header[0] & 15
	p.data = opcode == 0 || opcode == 1 || opcode == 2
	p.remaining = length
	if length == 0 {
		p.used = 0
		p.need = 0
	}
}

type activeStream struct {
	io.ReadWriteCloser
	runtime            *Runtime
	entry              *appEntry
	app                Record
	incoming, outgoing wsActivity
	once               sync.Once
	done               chan struct{}
	last               time.Time
	mu                 sync.Mutex
}

func (r *Runtime) watchStream(entry *appEntry, app Record, rw io.ReadWriteCloser) *activeStream {
	stream := &activeStream{ReadWriteCloser: rw, runtime: r, entry: entry, app: app, done: make(chan struct{})}
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stream.done:
				return
			case <-ticker.C:
				snap := entry.snapshot.Load()
				if !r.available.Load() || snap == nil || snap.record.Status != statusActive || snap.record.Generation != app.Generation {
					_ = stream.Close()
					return
				}
			}
		}
	}()
	return stream
}

func (s *activeStream) touch(active bool) {
	if !active {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.runtime.cfg.Now()
	if now.Sub(s.last) < time.Second {
		return
	}
	s.runtime.recordActivity(context.Background(), s.entry, s.app, now)
	s.last = now
}

func (s *activeStream) Read(b []byte) (int, error) {
	n, err := s.ReadWriteCloser.Read(b)
	s.touch(s.outgoing.feed(b[:n]))
	return n, err
}

func (s *activeStream) Write(b []byte) (int, error) {
	n, err := s.ReadWriteCloser.Write(b)
	s.touch(s.incoming.feed(b[:n]))
	return n, err
}

func (s *activeStream) Close() error {
	var err error
	s.once.Do(func() { close(s.done); err = s.ReadWriteCloser.Close() })
	return err
}

type pageData struct {
	Domain                                  string
	Error, Code, Return, URL, Confirm, CSRF string
	PairStart                               bool
	PairLifetimeMS                          int64
	App                                     Record
	Apps                                    []Record
}

func render(w http.ResponseWriter, data pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set(cacheControlHeader, cacheNoStore)
	_, _ = io.WriteString(w, managementPage(data))
}

func downloadAllowed(req *http.Request) bool {
	site := req.Header.Get("Sec-Fetch-Site")
	if site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := req.Header.Get("Origin")
	return origin == "" || origin == managementOrigin(req)
}

func pairingReturn(value string) string {
	target, err := url.Parse(value)
	if err != nil || target.IsAbs() || target.Host != "" || target.Opaque != "" {
		return "/"
	}
	return managementReturn(&http.Request{URL: target})
}

func managementReturn(req *http.Request) string {
	var path string
	switch req.URL.Path {
	case "/", "/view", "/confirm":
		path = req.URL.Path
	default:
		return "/"
	}
	if len(req.URL.RawQuery) > 4096 {
		return "/"
	}
	query := req.URL.Query()
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		for _, value := range query[key] {
			parts = append(parts, url.QueryEscape(key)+"="+url.QueryEscape(value))
		}
	}
	if len(parts) == 0 {
		return path
	}
	return path + "?" + strings.Join(parts, "&")
}

func appReturn(req *http.Request, id, value string) string {
	fallback := appOrigin(req, id) + "/"
	if len(value) > 4096 || strings.ContainsAny(value, "\r\n\\") {
		return fallback
	}
	target, err := url.Parse(value)
	if err != nil || target.Scheme != "https" || !acceptedAppHost(target.Host, id) || target.User != nil || target.Opaque != "" {
		return fallback
	}
	if target.Path == "" {
		target.Path = "/"
	}
	return target.String()
}

func managementOrigin(req *http.Request) string {
	host, ok := serve.CanonicalHost(req.Host)
	if ok {
		if _, domain, accepted := domainpolicy.Label(host, false); accepted {
			return "https://apps." + domain
		}
	}
	return ManagementOrigin()
}

func appOrigin(req *http.Request, id string) string {
	host, ok := serve.CanonicalHost(req.Host)
	if ok {
		if _, domain, accepted := domainpolicy.Label(host, false); accepted {
			return "https://" + id + "." + domain
		}
	}
	return URL(id)
}

func acceptedAppHost(host, id string) bool {
	label, _, ok := domainpolicy.Label(host, false)
	return ok && label == id
}

func viewManagerOrigin(req *http.Request) string {
	origin := req.URL.Query().Get("manager_domain")
	for _, domain := range domainpolicy.Domains() {
		if origin == "https://apps."+domain {
			return origin
		}
	}
	return managementOrigin(req)
}

func (r *Runtime) viewHostReady(host string) bool {
	_, _, accepted := domainpolicy.Label(host, false)
	return accepted && r.cfg.ViewHostReady != nil && r.cfg.ViewHostReady(host)
}
