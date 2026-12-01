package daemon

import (
	"context"
	"crypto/tls"
	"fmt"
	"time"

	"github.com/shaul/mesh/internal/privatetls"
)

type privateTLSRuntime struct {
	manager *privatetls.Manager
	tlsCfg  *tls.Config
	now     func() time.Time
}

func configurePrivateTLS(ctx context.Context, stateDir, configPath string, injected *privatetls.Manager, now func() time.Time) (*privateTLSRuntime, error) {
	if now == nil {
		now = time.Now
	}
	if injected != nil {
		return wrapPrivateTLSManager(injected, now), nil
	}
	if configPath == "" {
		return &privateTLSRuntime{now: now}, nil
	}
	cfg, err := privatetls.LoadConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("daemon: load private TLS config: %w", err)
	}
	var cachePEM func(context.Context, []byte, []byte) (string, error)
	mgr, err := privatetls.NewManager(privatetls.ManagerOptions{
		StateDir: stateDir,
		Config:   cfg,
		Now:      now,
		OnCache: func(fn func(context.Context, []byte, []byte) (string, error)) {
			cachePEM = fn
		},
	})
	if err != nil {
		return nil, fmt.Errorf("daemon: initialize private TLS manager: %w", err)
	}
	seeded, err := seedIntegrationTLS(ctx, cachePEM)
	if err != nil {
		mgr.Close()
		return nil, err
	}
	if !seeded {
		if err := mgr.ManageAsync(ctx); err != nil {
			mgr.Close()
			return nil, fmt.Errorf("daemon: start private TLS management: %w", err)
		}
	}
	return wrapPrivateTLSManager(mgr, now), nil
}

func wrapPrivateTLSManager(mgr *privatetls.Manager, now func() time.Time) *privateTLSRuntime {
	return &privateTLSRuntime{
		manager: mgr,
		tlsCfg:  mgr.TLSConfig(),
		now:     now,
	}
}

func (r *privateTLSRuntime) PrivateName() string {
	if r == nil || r.manager == nil {
		return ""
	}
	return r.manager.PrivateName()
}

func (r *privateTLSRuntime) PrivateNames() []string {
	if r == nil || r.manager == nil {
		return nil
	}
	return r.manager.PrivateNames()
}

func (r *privateTLSRuntime) MarkIngressReady() {
	if r != nil && r.manager != nil {
		r.manager.MarkIngressReady()
	}
}

func (r *privateTLSRuntime) WaitLiveCertificatesReady(ctx context.Context) error {
	if r == nil || r.manager == nil {
		return fmt.Errorf("daemon: live private TLS certificates are not configured")
	}
	if err := r.manager.WaitLiveCertificatesReady(ctx); err != nil {
		return fmt.Errorf("daemon: wait for live private TLS certificates: %w", err)
	}
	return nil
}

func (r *privateTLSRuntime) ViewHostReady(host string) bool {
	if r == nil || r.manager == nil {
		return false
	}
	return r.manager.ViewHostReady(host, r.now())
}

func (r *privateTLSRuntime) CheckAppServingReady(domains []string) error {
	if r == nil || r.manager == nil {
		return fmt.Errorf("app: publisher has no configured private HTTPS serving path")
	}
	if err := r.manager.AppDomainsReady(domains, r.now().UTC()); err != nil {
		return fmt.Errorf("app: private HTTPS serving is not ready: %w", err)
	}
	return nil
}

func (r *privateTLSRuntime) Close() error {
	if r == nil || r.manager == nil {
		return nil
	}
	r.manager.Close()
	return nil
}
