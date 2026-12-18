package serve

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"strings"

	"github.com/shaul/mesh/internal/domainpolicy"
)

func (r *Registry) HasPrivateHost(host string) bool {
	snapshot := r.snapshot.Load()
	return snapshot != nil && snapshot.privateHosts[host] != nil
}

// isPrivateHost reports whether host names a private service or a private app
// host on this machine.
func (r *Registry) isPrivateHost(snapshot *registrySnapshot, host string) bool {
	if snapshot.privateHosts[host] != nil {
		return true
	}
	router := r.appRouter.Load()
	return router != nil && (*router).HasHost(host)
}

// connectionServes reports whether a request for the private host may arrive on
// this connection. Browsers reuse an HTTP/2 connection for every host its
// certificate covers, so the SNI can name a sibling private host. The answer
// grants no access: the route for host still runs its own check.
func (r *Registry) connectionServes(snapshot *registrySnapshot, state *tls.ConnectionState, host string) bool {
	if state == nil {
		return true
	}
	sni, ok := CanonicalHost(state.ServerName)
	if !ok {
		return false
	}
	if sni == host {
		return true
	}
	return r.isPrivateHost(snapshot, sni) && presentedCertificateCovers(state, sni, host)
}

// presentedCertificateCovers checks the certificate sent in this connection's
// own handshake, which stays the same when the listener rotates certificates.
// It is absent on a resumed session, which is therefore refused.
func presentedCertificateCovers(state *tls.ConnectionState, hosts ...string) bool {
	if len(state.LocalCertificate) == 0 {
		return false
	}
	leaf, err := x509.ParseCertificate(state.LocalCertificate[0])
	if err != nil {
		return false
	}
	for _, host := range hosts {
		if leaf.VerifyHostname(host) != nil {
			return false
		}
	}
	return true
}

func redirectLegacyMount(root http.Handler, prefix string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		escaped := request.URL.EscapedPath()
		if escaped != prefix && !strings.HasPrefix(escaped, prefix+"/") {
			root.ServeHTTP(w, request)
			return
		}
		target := "/" + strings.TrimLeft(strings.TrimPrefix(escaped, prefix), "/")
		if request.URL.RawQuery != "" {
			target += "?" + request.URL.RawQuery
		}
		http.Redirect(w, request, target, http.StatusTemporaryRedirect) //nolint:gosec // The target has exactly one leading slash and retains only an escaped path and query.
	})
}

func ValidatePrivateServiceHost(host string) error {
	if host == "" {
		return fmt.Errorf("serve: private service host is empty")
	}
	if err := ValidateDeploymentHost(host); err != nil {
		return err
	}
	label, _, _ := domainpolicy.Label(host, false)
	if label == "apps" || len(label) == 4 && strings.Trim(label, "0123456789abcdefghjkmnpqrstvwxyz") == "" {
		return fmt.Errorf("serve: private service host %q is reserved for temporary apps", host)
	}
	return nil
}

func servePrivateHost(w http.ResponseWriter, request *http.Request, host string, handler http.Handler) {
	if !AmbientOwnerAllowed(request, privateRequestOrigin(request), AllowOriginlessWebSocket) {
		http.Error(w, "cross-site request to private service", http.StatusForbidden)
		return
	}
	handler.ServeHTTP(w, request)
}

func validatePrivateHostService(service Service) error {
	if service.PrivateHost == "" {
		return nil
	}
	if service.LocalOnly {
		return fmt.Errorf("serve: private host requires a tailnet-only service")
	}
	if err := ValidatePrivateServiceHost(service.PrivateHost); err != nil {
		return fmt.Errorf("serve: private host: %w", err)
	}
	return nil
}
