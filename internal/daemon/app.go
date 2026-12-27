package daemon

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shaul/mesh/internal/access"
	"github.com/shaul/mesh/internal/apps"
	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/fleetshare"
	"github.com/shaul/mesh/internal/hostmetrics"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/inhibit"
	"github.com/shaul/mesh/internal/machinename"
	"github.com/shaul/mesh/internal/privatetls"
	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sshd"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/tailnet"
	"github.com/shaul/mesh/internal/usage"
	"github.com/shaul/mesh/internal/worker"
)

const (
	defaultReconcileInterval          = time.Second
	defaultTailnetAddressPollInterval = 30 * time.Second
	defaultTailnetDiscoveryTimeout    = 15 * time.Second
	defaultWebSocketPath              = "/mesh"
	databaseName                      = "mesh.db"
	sessionsDirectoryName             = "s"
)

// Config identifies the state and optional listeners owned by a daemon. Zero
// TailnetPort and SSHPort values disable their corresponding listeners. Zero
// connection caps select the defaults for Unix and Tailnet independently.
type Config struct {
	FleetShare                  *fleetshare.Service
	SubscriberLimit             int
	UnixConnectionLimit         int
	TailnetConnectionLimit      int
	SSHSessionHandler           sshd.SessionHandlerFactory
	WakePeerIdentity            func(context.Context, string) (string, error)
	StateDir                    string
	ConfigDir                   string
	FleetMembershipPath         string
	TailnetPort                 uint16
	SSHPort                     uint16
	WebSocketPath               string
	HTTPSPort                   uint16
	TailscaleServeProxyProtocol bool
	TLSConfigPath               string
	EnableApps                  bool
	AppDataRoot                 string
	TailscaleServe              bool
	// HibernateIdle stops a registered agent once its session has been
	// detached and quiet this long. Zero leaves every session running.
	HibernateIdle time.Duration
	ReportError   func(error)
	// SpawnHelpers enables the standby worker and SSH socket activation.
	// Embedded daemons may not have a Mesh executable to launch.
	SpawnHelpers bool
}

type runOptions struct {
	listen                  func(string, string) (net.Listener, error)
	now                     func() time.Time
	bootID                  func() string
	discoverSelf            func(context.Context) (tailnet.Peer, error)
	discoverPeers           func(context.Context) ([]tailnet.Peer, error)
	validateServeAddresses  func([]string) error
	reconcileInterval       time.Duration
	tailnetPollInterval     time.Duration
	tailnetDiscoveryTimeout time.Duration
	runCommand              externalCommand
	verifyServeForward      serveForwardVerifier
	tailscaleTimeout        time.Duration
	serveSSH                func(context.Context, sshd.Config) error
	tlsManager              *privatetls.Manager
	networkOwners           func(context.Context, netip.Addr) ([]string, error)
	// launch replaces the worker launcher; nil uses worker.LaunchDetached.
	launch func(worker.LaunchConfig) (worker.Launched, error)
}

func defaultRunOptions() runOptions {
	return runOptions{
		now:                     time.Now,
		bootID:                  worker.BootID,
		discoverSelf:            tailnet.Self,
		discoverPeers:           tailnet.Peers,
		validateServeAddresses:  validateTailscaleServeAddresses,
		reconcileInterval:       defaultReconcileInterval,
		tailnetPollInterval:     defaultTailnetAddressPollInterval,
		tailnetDiscoveryTimeout: defaultTailnetDiscoveryTimeout,
		runCommand:              runExternalCommand,
		verifyServeForward:      tailnet.VerifyServeForward,
		tailscaleTimeout:        defaultTailscaleServeTimeout,
		serveSSH:                func(ctx context.Context, cfg sshd.Config) error { return sshd.Serve(ctx, cfg) },
	}
}

// SocketPath returns the local protocol socket owned by a daemon in stateDir.
func SocketPath(stateDir string) string {
	return filepath.Join(stateDir, daemonSocketName)
}

// Run discovers local workers and serves clients until ctx is cancelled. It
// never waits for, signals, or otherwise owns a worker process.
func Run(ctx context.Context, cfg Config) error {
	return run(ctx, cfg, defaultRunOptions())
}

func run(ctx context.Context, cfg Config, opts runOptions) (runErr error) {
	if ctx == nil {
		return errors.New("daemon: nil context")
	}
	if ctx.Err() != nil {
		return nil
	}
	if cfg.StateDir == "" {
		return errors.New("daemon: state directory is empty")
	}
	if opts.now == nil || opts.bootID == nil || opts.discoverSelf == nil {
		return errors.New("daemon: incomplete runtime dependencies")
	}
	if opts.reconcileInterval <= 0 {
		return errors.New("daemon: reconciliation interval must be positive")
	}
	if cfg.HTTPSPort != 0 && (opts.verifyServeForward == nil || opts.tailscaleTimeout <= 0) {
		return errors.New("daemon: incomplete private HTTPS forwarding dependencies")
	}
	if cfg.TailscaleServeProxyProtocol && cfg.HTTPSPort == 0 {
		return errors.New("daemon: Tailscale PROXY metadata requires private HTTPS")
	}
	if cfg.EnableApps {
		if cfg.HTTPSPort == 0 || (cfg.TLSConfigPath == "" && opts.tlsManager == nil) {
			return errors.New("daemon: temporary apps require private HTTPS (--https-port and --tls-config)")
		}
		if !cfg.TailscaleServeProxyProtocol {
			return errors.New("daemon: temporary apps require verified Tailnet PROXY ingress (--tailscale-serve-proxy-protocol)")
		}
	}
	if cfg.SSHPort != 0 && opts.serveSSH == nil {
		return errors.New("daemon: incomplete SSH runtime dependencies")
	}
	if cfg.TailscaleServe {
		if cfg.HTTPSPort == 0 {
			return errors.New("daemon: Tailscale Serve requires a non-zero HTTPS port")
		}
		if cfg.TailnetPort == 0 {
			return errors.New("daemon: Tailscale Serve requires a non-zero Tailnet control port")
		}
		if cfg.TailnetPort == 443 {
			return errors.New("daemon: Tailscale Serve TCP/443 conflicts with the direct Tailnet listener on port 443")
		}
		if opts.runCommand == nil || opts.validateServeAddresses == nil || opts.tailnetPollInterval <= 0 || opts.tailnetDiscoveryTimeout <= 0 {
			return errors.New("daemon: incomplete Tailscale Serve runtime dependencies")
		}
	}
	if cfg.WebSocketPath == "" {
		cfg.WebSocketPath = defaultWebSocketPath
	}
	if err := validateWebSocketPath(cfg.WebSocketPath); err != nil {
		return err
	}
	requiresStableTailnetControl := cfg.TailscaleServe
	if requiresStableTailnetControl && (opts.tailnetPollInterval <= 0 || opts.tailnetDiscoveryTimeout <= 0) {
		return errors.New("daemon: stable Tailnet control requires positive discovery and monitor timeouts")
	}

	if cfg.SubscriberLimit < 0 {
		return errors.New("daemon: subscriber limit must be nonnegative")
	}
	stateDir, err := filepath.Abs(cfg.StateDir)
	if err != nil {
		return fmt.Errorf("daemon: resolve state directory %s: %w", cfg.StateDir, err)
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("daemon: resolve service home: %w", err)
	}
	homeDir, err = filepath.Abs(homeDir)
	if err != nil {
		return fmt.Errorf("daemon: resolve service home %s: %w", homeDir, err)
	}
	sessionsDir := filepath.Join(stateDir, sessionsDirectoryName)
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		return fmt.Errorf("daemon: create sessions directory %s: %w", sessionsDir, err)
	}
	lock, err := acquireDaemonLock(filepath.Join(stateDir, daemonLockName))
	if err != nil {
		return err
	}
	defer func() {
		runErr = errors.Join(runErr, lock.release())
	}()
	daemonCtx, cancelDaemon := context.WithCancel(ctx)
	defer cancelDaemon()

	readiness := &daemonReadiness{ctx: daemonCtx}
	updater := localUpdater(stateDir, readiness.ready)
	if updater != nil {
		if err := updater.Resume(); err != nil {
			log.Printf("daemon: recover Mesh update: %v", err)
		}
	}

	meshHost, meshPrivateKey, err := identity.LoadOrCreate(stateDir)
	if err != nil {
		return fmt.Errorf("daemon: load host identity: %w", err)
	}
	reporter := newErrorReporter(cfg.ReportError)
	defer reporter.shutdown()
	power, err := newWakeController(daemonCtx, stateDir, meshPrivateKey, opts.discoverPeers, cfg.WakePeerIdentity)
	if err != nil {
		return fmt.Errorf("daemon: configure waking: %w", err)
	}
	var tailnetAddrs []string
	var tailnetNames []string
	var tailscaleName *string
	if cfg.TailnetPort != 0 || cfg.SSHPort != 0 {
		disabledListeners := "Tailnet control listener"
		if cfg.SSHPort != 0 {
			disabledListeners = "SSH listener"
			if cfg.TailnetPort != 0 {
				disabledListeners = "Tailnet control and SSH listeners"
			}
		}
		// Bound discovery always, not only for the registry roles. A
		// wedged tailscale binary here blocks after the daemon lock is held and
		// before the Unix socket exists, so the host looks started, refuses a
		// second daemon, and answers nothing.
		discoveryCtx := daemonCtx
		cancelDiscovery := func() {}
		if opts.tailnetDiscoveryTimeout > 0 {
			discoveryCtx, cancelDiscovery = context.WithTimeout(daemonCtx, opts.tailnetDiscoveryTimeout)
		}
		peer, discoverErr := opts.discoverSelf(discoveryCtx)
		cancelDiscovery()
		if discoverErr != nil {
			if daemonCtx.Err() != nil {
				return nil
			}
			if requiresStableTailnetControl {
				return fmt.Errorf("daemon: discover Tailscale addresses required by configured private registry networking: %w", discoverErr)
			}
			reporter.report(fmt.Errorf("daemon: %s disabled: %w", disabledListeners, discoverErr))
		} else {
			tailnetAddrs, err = normalizeTailnetAddresses(peer.Addrs)
			if err != nil {
				return fmt.Errorf("daemon: normalize discovered Tailscale addresses: %w", err)
			}
			if peer.Name != "" {
				name := peer.Name
				tailscaleName = &name
				shortName, _, _ := strings.Cut(name, ".")
				tailnetNames = []string{name, shortName}
			}
			if len(tailnetAddrs) == 0 {
				if requiresStableTailnetControl {
					return errors.New("daemon: configured private registry networking requires at least one discovered Tailscale address")
				}
				reporter.report(fmt.Errorf("daemon: %s disabled: this host has no Tailscale addresses", disabledListeners))
			}
			if cfg.TailscaleServe {
				if err := opts.validateServeAddresses(tailnetAddrs); err != nil {
					return err
				}
			} else if requiresStableTailnetControl {
				if err := validateTailscaleControlAddresses(tailnetAddrs); err != nil {
					return err
				}
			}
		}
	}
	sshAddrs := tailnetAddrs
	if cfg.SSHPort != 0 && len(sshAddrs) > 0 {
		if err := validateTailscaleControlAddresses(sshAddrs); err != nil {
			reporter.report(fmt.Errorf("daemon: SSH listener disabled: %w", err))
			sshAddrs = nil
		}
	}

	osName, _ := os.Hostname()
	initialName := osName
	if tailscaleName != nil {
		initialName = *tailscaleName
	}
	names, err := machinename.Open(daemonCtx, stateDir, meshHost.ID, machinename.Initial(meshHost.ID, initialName, osName))
	if err != nil {
		return fmt.Errorf("daemon: load machine name: %w", err)
	}
	now := opts.now().UTC()
	host := storage.Host{
		ID:            storage.HostID(meshHost.ID),
		MeshIdentity:  meshHost.ID,
		TailscaleName: tailscaleName,
		LastSeenAt:    now,
	}
	store, err := storage.Open(daemonCtx, filepath.Join(stateDir, databaseName))
	if err != nil {
		return err
	}
	defer func() {
		runErr = errors.Join(runErr, store.Close())
	}()
	services, err := store.ListServices(daemonCtx)
	if err != nil {
		return fmt.Errorf("daemon: restore services: %w", err)
	}
	serviceRegistry, err := meshserve.NewRegistryWithReservedPrefix(services, cfg.WebSocketPath)
	if err != nil {
		return fmt.Errorf("daemon: restore services: %w", err)
	}
	state := newStateBroker(cfg.SubscriberLimit, opts.now)
	metrics := hostmetrics.New()
	serviceControl, err := newServiceController(daemonCtx, homeDir, store, serviceRegistry)
	if err != nil {
		return err
	}
	tlsRuntime, err := configurePrivateTLS(daemonCtx, stateDir, cfg.TLSConfigPath, opts.tlsManager, opts.now)
	if err != nil {
		return err
	}
	defer func() {
		runErr = errors.Join(runErr, tlsRuntime.Close())
	}()

	serviceControl.onCommitted = state.servicesCommitted
	serviceControl.publishCommitted()
	inhibitor := inhibit.New(reporter.report)
	defer func() { runErr = errors.Join(runErr, inhibitor.Close()) }()
	catalog, err := NewCatalog(CatalogConfig{
		OnReconcile:   syncSleepInhibitor(inhibitor.Update),
		OnChange:      state.sessionsChanged,
		OnObservation: state.observeSessions,
		SessionsDir:   sessionsDir,
		Host:          host,
		Store:         store,
		Probe:         newUnixWorkerProbe(),
		BootID:        opts.bootID,
		Now:           opts.now,
	})
	if err != nil {
		return err
	}
	if err := catalog.Reconcile(daemonCtx); err != nil {
		return err
	}
	state.seedSessions(catalog.previous)
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(daemonCtx), 5*time.Second)
		defer cancel()
		runErr = errors.Join(runErr, catalog.FlushHost(flushCtx))
	}()
	connector, err := newWorkerConnector(sessionsDir, catalog)
	if err != nil {
		return err
	}
	readiness.expected = configuredListeners(cfg.TailnetPort, cfg.SSHPort, cfg.HTTPSPort, len(tailnetAddrs))
	lifecycle, err := newLifecycle(lifecycleConfig{
		Names:       names,
		NameChanged: state.hostChanged,
		Context:     daemonCtx,
		Catalog:     catalog,
		Connector:   connector,
		Host:        host,
		PrivateName: tlsRuntime.PrivateName,
		WakeInfo:    power.info,
		SessionsDir: sessionsDir,
		Launch:      opts.launch,
	})
	if err != nil {
		return err
	}
	lifecycle.ready = readiness.ready
	if updater != nil {
		lifecycle.updateStatus = updater.Status
	}
	if err := lifecycle.restoreExecution(daemonCtx); err != nil {
		reporter.report(err)
	}
	defer lifecycle.closeExecution()
	defer lifecycle.standbys.close()
	defer lifecycle.runs.shutdown(runShutdownBudget)
	if cfg.SpawnHelpers {
		closePool := activateSSHPool(daemonCtx, stateDir, helperExecutable(lifecycle.executable), reporter)
		defer closePool()
		go lifecycle.standbys.activate()
	}
	state.hostChanged(lifecycle.declaredHostInfo())
	demand := newDemandManager(daemonCtx, lifecycle, reporter.report)
	defer demand.Close()
	if err := demand.restoreRuntime(store); err != nil {
		return err
	}
	serviceControl.demand = demand
	demand.onChange = state.serviceDemandChanged
	serviceRegistry.SetDemandGate(demand, demand.logger)
	// Bind listeners and adopt sessions a previous daemon started before any
	// client can ask about them.
	demand.Sync(serviceRegistry.Services())
	serviceControl.publishCommitted()

	appsHolder, appRouter, err := initPrivateAppsRuntime(daemonCtx, cfg, opts, stateDir, meshPrivateKey, tailnetNames, store, lifecycle, demand, serviceRegistry, tlsRuntime, reporter)
	if err != nil {
		return err
	}
	if appsHolder != nil {
		// LIFO defer runs appsHolder.Close() BEFORE store.Close() so active
		// HTTP/control users and reloads drain cleanly before SQLite closes.
		defer appsHolder.Close()
		serviceControl.guard = appServiceGuard(appsHolder)
		serviceRegistry.SetAppHostRouter(appRouter)
	}

	server, err := newClientServer(lifecycle, connector, serviceControl)
	if err != nil {
		return err
	}
	quota, usageErr := usage.Open(daemonCtx, cfg.ConfigDir, stateDir, meshHost.ID, opts.bootID())
	server.usageErr = usageErr
	if quota != nil {
		server.usage = quota
		defer quota.Close()
	}
	if cfg.FleetShare != nil {
		server.fleet = cfg.FleetShare
		sharingDone := make(chan struct{})
		go func() { defer close(sharingDone); cfg.FleetShare.Run(daemonCtx) }()
		defer func() { cancelDaemon(); <-sharingDone }()
	}
	projectionDone := make(chan struct{})
	go func() { defer close(projectionDone); state.runProjection(daemonCtx, lifecycle) }()
	defer func() { cancelDaemon(); <-projectionDone }()
	server.state = state
	server.metrics = metrics
	memoryDone := make(chan struct{})
	go func() { defer close(memoryDone); state.runMemory(daemonCtx, lifecycle) }()
	defer func() { cancelDaemon(); <-memoryDone }()
	metricsDone := make(chan struct{})
	go func() { defer close(metricsDone); metrics.Run(daemonCtx, state.metricsChanged) }()
	defer func() { cancelDaemon(); <-metricsDone }()
	server.wake = power
	appCtrl := &appController{}
	if appsHolder != nil {
		appCtrl.holder = appsHolder
		appCtrl.checkServing = func() error {
			if cfg.HTTPSPort == 0 || tlsRuntime == nil || tlsRuntime.tlsCfg == nil || !cfg.TailscaleServeProxyProtocol {
				return errors.New("app: publisher has no configured private HTTPS serving path")
			}
			return tlsRuntime.CheckAppServingReady(domainpolicy.Domains())
		}
	}
	server.apps = appCtrl
	membershipPath := cfg.FleetMembershipPath
	if membershipPath == "" {
		membershipPath = fleetMembershipPath(cfg.ConfigDir)
	}
	profileAdministrator := func(id string) bool { return identity.ProfileAdministrator(stateDir, meshHost.ID, id) }
	fleetProfile := newFleetProfileController(stateDir, membershipPath, meshHost.ID, meshPrivateKey, profileAdministrator, reporter.report)
	server.fleetProfile = fleetProfile
	fleetProfileDone := make(chan struct{})
	go func() { defer close(fleetProfileDone); fleetProfile.Run(daemonCtx) }()
	defer func() { cancelDaemon(); <-fleetProfileDone }()
	server.localUpdates = updater
	files := newFileController(string(meshHost.ID))
	files.contexts = lifecycle.fileContext
	server.files = files
	server.context = &agentContextController{configDir: cfg.ConfigDir, stateDir: stateDir, hostID: meshHost.ID, trusted: profileAdministrator}

	controlAddrs := tailnetAddrs
	if cfg.TailnetPort == 0 {
		controlAddrs = nil
	}
	var privateAppHost func(string) bool
	if appRouter != nil {
		privateAppHost = appRouter.HasHost
	}
	listener, err := validateListenerConfig(daemonCtx, ListenerConfig{
		StateDir:                   stateDir,
		UnixConnectionLimit:        cfg.UnixConnectionLimit,
		TailnetConnectionLimit:     cfg.TailnetConnectionLimit,
		TailnetAddrs:               controlAddrs,
		TailnetNames:               tailnetNames,
		PrivateName:                tlsRuntime.PrivateName,
		PrivateNames:               tlsRuntime.PrivateNames,
		PrivateServiceHost:         serviceRegistry.HasPrivateHost,
		PrivateAppHost:             privateAppHost,
		TailnetPort:                cfg.TailnetPort,
		WebSocketPath:              cfg.WebSocketPath,
		HTTPHandler:                serviceRegistry,
		HTTPSPort:                  cfg.HTTPSPort,
		HTTPSProxyProtocol:         cfg.TailscaleServeProxyProtocol,
		TLSConfig:                  tlsRuntime.tlsCfg,
		RequireAllTailnetListeners: requiresStableTailnetControl,
		ReportError:                reporter.report,
	}, server.Handle)
	if err != nil {
		return err
	}
	if opts.listen != nil {
		listener.listen = opts.listen
	}
	if cfg.SSHPort != 0 {
		var sessionHandler sshd.SessionHandler
		if cfg.SSHSessionHandler != nil {
			sessionHandler = cfg.SSHSessionHandler(stateDir)
		}
		scopes, err := access.Open(stateDir, meshHost.ID, opts.now)
		if err != nil {
			return fmt.Errorf("daemon: configure SSH scoped registrations: %w", err)
		}
		for _, address := range sshAddrs {
			listener.sshConfigs = append(listener.sshConfigs, sshd.Config{ScopeMembership: func(id string) (bool, error) { return scopes.Membership(access.Subject(id)) },
				Handler:        sessionHandler,
				Services:       serviceRegistry,
				HostKey:        meshPrivateKey,
				AuthorizedKeys: filepath.Join(stateDir, "authorized_keys"),
				Addr:           net.JoinHostPort(address, strconv.Itoa(int(cfg.SSHPort))),
			})
		}
		listener.serveSSH = opts.serveSSH
	}
	listenersReady := make(chan struct{})
	localUpdatesDone := make(chan struct{})
	restartForUpdate := false
	go func() {
		defer close(localUpdatesDone)
		if server.localUpdates == nil {
			return
		}
		select {
		case <-listenersReady:
		case <-daemonCtx.Done():
			return
		}
		server.localUpdates.Run(daemonCtx, reporter.report, func() {
			restartForUpdate = true
			cancelDaemon()
		})
	}()
	readiness.addNetworkProbes(listener)
	if cfg.HTTPSPort != 0 {
		listener.httpsProbeName = tlsRuntime.manager.ProbeName()
		readiness.probes = append(readiness.probes, func(ctx context.Context) bool {
			return tlsRuntime.WaitLiveCertificatesReady(ctx) == nil
		})
	}
	if appCtrl.checkServing != nil {
		readiness.probes = append(readiness.probes, func(context.Context) bool { return appCtrl.checkServing() == nil })
	}
	listener.readiness = readiness
	if updater != nil {
		listener.updateHealth = updateHealthSnapshot(readiness.ready)
	}
	listener.ready = func(readyCtx context.Context) error {
		servePort := cfg.HTTPSPort
		if cfg.TailscaleServe {
			certCtx, cancelCert := context.WithTimeout(readyCtx, opts.tailscaleTimeout)
			certErr := tlsRuntime.WaitLiveCertificatesReady(certCtx)
			cancelCert()
			if certErr != nil {
				return fmt.Errorf("daemon: live certificates must cover configured authorities before switching Tailscale Serve: %w", certErr)
			}
			if err := configureTailscaleServe(readyCtx, servePort, cfg.TailscaleServeProxyProtocol, opts.tailscaleTimeout, opts.runCommand); err != nil {
				return err
			}
		}
		if cfg.HTTPSPort != 0 {
			verify := opts.verifyServeForward
			if cfg.TailscaleServeProxyProtocol {
				verify = tailnet.VerifyServeProxyForward
			}
			if err := verifyTailscaleServeForward(readyCtx, servePort, opts.tailscaleTimeout, verify); err != nil {
				return err
			}
			tlsRuntime.MarkIngressReady()
		}
		readiness.setup.Store(true)
		close(listenersReady)
		return nil
	}

	powerDone := make(chan struct{})
	go func() {
		defer close(powerDone)
		power.run(daemonCtx, listenersReady, cfg.TailnetPort != 0)
	}()
	reconciled := make(chan struct{})
	go func() {
		defer close(reconciled)
		reconcilePeriodically(daemonCtx, catalog, opts.reconcileInterval, reporter, func() {
			reporter.report(lifecycle.restoreExecution(daemonCtx))
			state.hostChanged(lifecycle.declaredHostInfo())
			if state.hasTopic("services") {
				serviceControl.observeRegistry(daemonCtx, state.observeServices)
			}
		})
	}()
	demandDone := make(chan struct{})
	go func() {
		defer close(demandDone)
		demand.Run(daemonCtx, demandSuperviseInterval)
	}()
	hibernated := make(chan struct{})
	go func() {
		defer close(hibernated)
		if cfg.HibernateIdle <= 0 {
			return
		}
		idle := &hibernator{lifecycle: lifecycle, idle: cfg.HibernateIdle, now: opts.now, refused: map[storage.SessionID]string{}}
		idle.run(daemonCtx, hibernationInterval(cfg.HibernateIdle))
	}()
	appsDone := make(chan struct{})
	go func() {
		defer close(appsDone)
		runAppMaintenance(daemonCtx, listenersReady, appsHolder, reporter)
	}()
	tailnetMonitorDone := make(chan error, 1)
	// Watch Tailnet addresses whenever a listener depends on them, not only for
	// the registry roles. Startup discovery is one shot: if tailscaled
	// was not up yet, the tailnet control and SSH listeners were never created
	// for the life of the process, while the daemon kept serving the Unix
	// socket and so looked healthy to both systemd and launchd. The shipped
	// unit is a user unit, so its After=tailscaled.service cannot order against
	// a system unit and this is the ordinary boot race, not an edge case. The
	// monitor's existing address-changed path already restarts the daemon;
	// starting from the addresses we actually have makes it cover "none yet"
	// as well as "changed since".
	watchTailnetAddresses := requiresStableTailnetControl || cfg.TailnetPort != 0 || cfg.SSHPort != 0
	go func() {
		if !watchTailnetAddresses || opts.tailnetPollInterval <= 0 || opts.tailnetDiscoveryTimeout <= 0 {
			tailnetMonitorDone <- nil
			return
		}
		select {
		case <-listenersReady:
		case <-daemonCtx.Done():
			tailnetMonitorDone <- nil
			return
		}
		validateAddresses := validateTailscaleControlAddresses
		if cfg.TailscaleServe {
			validateAddresses = opts.validateServeAddresses
		}
		monitorErr := monitorTailnetAddresses(
			daemonCtx,
			opts.tailnetPollInterval,
			opts.tailnetDiscoveryTimeout,
			tailnetAddrs,
			opts.discoverSelf,
			validateAddresses,
			reporter.report,
		)
		if monitorErr != nil {
			cancelDaemon()
		}
		tailnetMonitorDone <- monitorErr
	}()
	serveErr := serveListeners(daemonCtx, cancelDaemon, listener, server.Handle)
	cancelDaemon()
	<-localUpdatesDone
	<-powerDone
	<-reconciled
	<-demandDone
	<-hibernated
	<-appsDone
	if restartForUpdate {
		serveErr = errors.Join(serveErr, ErrUpgradeRestart)
	}
	return errors.Join(serveErr, <-tailnetMonitorDone)
}

func initPrivateAppsRuntime(
	ctx context.Context,
	cfg Config,
	opts runOptions,
	stateDir string,
	meshPrivateKey ed25519.PrivateKey,
	tailnetNames []string,
	store *storage.Store,
	lifecycle *lifecycle,
	demand *demandManager,
	serviceRegistry *meshserve.Registry,
	tlsRuntime *privateTLSRuntime,
	reporter *errorReporter,
) (*apps.Holder, *privateAppsRouter, error) {
	if !cfg.EnableApps {
		return nil, nil, nil
	}
	ownerID := base64.RawURLEncoding.EncodeToString(meshPrivateKey.Public().(ed25519.PublicKey))
	dataRoot := appDataRoot(cfg.AppDataRoot, stateDir)
	if err := runLegacyAppCutover(ctx, store, lifecycle, ownerID, opts.now()); err != nil {
		return nil, nil, err
	}
	if err := stopVerifiedInterruptedSetupWorkers(ctx, lifecycle, dataRoot); err != nil {
		return nil, nil, err
	}
	if err := restoreActiveAppServerRoutes(ctx, store, demand); err != nil {
		return nil, nil, err
	}
	networkOwners := resolveAppNetworkOwners(opts.networkOwners, tailnetNames, ownerID)
	holder, err := apps.NewHolder(ctx, apps.HolderConfig{
		Store:         store,
		Key:           meshPrivateKey,
		DataRoot:      dataRoot,
		Workers:       managedAppWorkers{demand: demand, lifecycle: lifecycle},
		CheckHosting:  checkAppHosting(serviceRegistry),
		ViewHostReady: tlsRuntime.ViewHostReady,
		ClientIP:      appClientAddress,
		NetworkOwners: networkOwners,
		Now:           opts.now,
		ReportError:   reporter.report,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("daemon: configure temporary apps: %w", err)
	}
	return holder, newPrivateAppsRouter(holder, networkOwners), nil
}

func resolveAppNetworkOwners(
	override func(context.Context, netip.Addr) ([]string, error),
	tailnetNames []string,
	ownerID string,
) func(context.Context, netip.Addr) ([]string, error) {
	if override != nil {
		return override
	}
	origins := map[string]string{}
	for _, name := range tailnetNames {
		if trimmed := strings.TrimSuffix(name, "."); trimmed != "" {
			origins[trimmed] = ownerID
		}
	}
	return tailnet.OwnerResolver(origins)
}

func reconcilePeriodically(ctx context.Context, catalog *Catalog, interval time.Duration, reporter *errorReporter, observers ...func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := catalog.Reconcile(ctx); err != nil && ctx.Err() == nil {
				reporter.report(fmt.Errorf("daemon: periodic reconciliation: %w", err))
			}
			for _, observe := range observers {
				observe()
			}
		}
	}
}
