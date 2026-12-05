package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadinessRequiresEveryConfiguredListenerAndSetup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := daemonReadiness{ctx: ctx, expected: configuredListeners(7337, 2222, 8443, 2)}
	for range 5 {
		start, _ := r.check()
		start()
		start()
	}
	if r.ready() {
		t.Fatal("listeners alone do not complete setup")
	}
	r.setup.Store(true)
	if r.ready() {
		t.Fatal("five of six configured listeners must not be ready")
	}
	start, stop := r.check()
	start()
	if !r.ready() {
		t.Fatal("all six listeners and completed setup must be ready")
	}
	stop()
	if r.ready() {
		t.Fatal("a listener that stopped must make the daemon unready")
	}
	start, _ = r.check()
	start()
	cancel()
	if r.ready() {
		t.Fatal("a shutting down daemon must be unready")
	}
}

func TestReadinessCountsConfiguredPortsEvenWithoutDiscoveredAddresses(t *testing.T) {
	r := daemonReadiness{ctx: t.Context(), expected: configuredListeners(7337, 2222, 0, 0)}
	r.setup.Store(true)
	unix, _ := r.check()
	unix()
	if r.ready() {
		t.Fatal("Unix control alone cannot satisfy configured Tailnet and SSH ports")
	}
}

func TestControlReadinessRequiresAnAnswerFromTheControlRoute(t *testing.T) {
	server := httptest.NewServer(newWebSocketServer(t.Context(), listenerConfig{webSocketPath: "/mesh"}, nil).Handler)
	defer server.Close()
	if !respondsOnControl(t.Context(), server.URL+"/mesh") {
		t.Fatal("the actual control HTTP handler did not satisfy its readiness probe")
	}
	if respondsOnControl(t.Context(), server.URL+"/other") {
		t.Fatal("a reply from another HTTP route satisfied the control probe")
	}

	idle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer idle.Close()
	ctx, cancel := context.WithTimeout(t.Context(), listenerProbeBudget)
	defer cancel()
	if respondsOnControl(ctx, idle.URL+"/mesh") {
		t.Fatal("the bound but nonresponsive HTTP endpoint satisfied readiness")
	}
}
