package daemon

import (
	"context"
	"net/http"
	"net/netip"
	"time"

	meshserve "github.com/shaul/mesh/internal/serve"
)

type privateAppRouter interface {
	HasHost(string) bool
	ServeHost(http.ResponseWriter, *http.Request, string) bool
}

// privateAppsRouter enforces verified Tailnet PROXY ingress and exact TLS SNI
// match before dispatching private app or management hosts into apps.Holder.
type privateAppsRouter struct {
	apps   privateAppRouter
	owners func(context.Context, netip.Addr) ([]string, error)
}

func newPrivateAppsRouter(apps privateAppRouter, owners func(context.Context, netip.Addr) ([]string, error)) *privateAppsRouter {
	return &privateAppsRouter{apps: apps, owners: owners}
}

func appClientAddress(request *http.Request) netip.Addr {
	peer, err := netip.ParseAddrPort(request.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return peer.Addr().Unmap()
}

func (h *privateAppsRouter) HasHost(host string) bool {
	return h != nil && h.apps != nil && h.apps.HasHost(host)
}

func (h *privateAppsRouter) ServeHost(w http.ResponseWriter, r *http.Request, host string) bool {
	if !h.HasHost(host) {
		return false
	}
	if r.TLS == nil {
		http.NotFound(w, r)
		return true
	}
	sni, valid := meshserve.CanonicalHost(r.TLS.ServerName)
	if !valid || sni != host {
		w.WriteHeader(http.StatusMisdirectedRequest)
		return true
	}
	if !h.admitted(r) {
		http.NotFound(w, r)
		return true
	}
	if !h.apps.ServeHost(w, r, host) {
		http.NotFound(w, r)
	}
	return true
}

// The TLS listener authenticates the PROXY source before this handler runs.
// Forwarded headers and browser cookies never establish private ingress.
func (h *privateAppsRouter) admitted(r *http.Request) bool {
	if h.owners == nil {
		return false
	}
	address := appClientAddress(r)
	if !netip.MustParsePrefix("100.64.0.0/10").Contains(address) && !netip.MustParsePrefix("fd7a:115c:a1e0::/48").Contains(address) {
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	owners, err := h.owners(ctx, address)
	return err == nil && len(owners) != 0
}
