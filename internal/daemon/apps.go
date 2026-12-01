package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shaul/mesh/internal/apps"
	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/sockdiag"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/worker"
)

const (
	appSweepInterval = 15 * time.Second
	appReadyTimeout  = 30 * time.Second
	appSetupTimeout  = 2 * time.Minute
)

type appControlTarget interface {
	Handle(context.Context, apps.Request) (apps.Result, error)
}

type appController struct {
	holder appControlTarget
}

func (c *appController) HandleControl(ctx context.Context, q protocol.Control) (protocol.Control, bool, error) {
	if q.Type != protocol.TypeAppRequest {
		return protocol.Control{}, false, nil
	}
	response := protocol.Control{Type: protocol.TypeAppResult, RequestID: q.RequestID}
	if local, _ := ctx.Value(localClientKey{}).(bool); !local {
		return response, true, errors.New("app: owner operations require the host's local Unix socket")
	}
	if c.holder == nil {
		return response, true, errors.New("app: temporary apps are not enabled on this host (start daemon with --apps)")
	}
	var request apps.Request
	if err := decodeAppControl(q.App, &request); err != nil {
		return response, true, err
	}
	result, err := c.holder.Handle(ctx, request)
	if err != nil {
		return response, true, fmt.Errorf("daemon: handle app control: %w", err)
	}
	response.App, err = json.Marshal(result)
	if err != nil {
		return response, true, fmt.Errorf("daemon: encode app response: %w", err)
	}
	return response, true, nil
}

func decodeAppControl(data []byte, value any) error {
	if len(data) == 0 || len(data) > 1<<20 {
		return errors.New("app: control payload exceeds 1 MiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("app: invalid control: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("app: trailing control data")
	}
	return nil
}

// managedAppWorkers connects temporary apps to the shared daemon route manager
// and service_runtime for exact managed server attempts and bounded setup runs.
type managedAppWorkers struct {
	demand    *demandManager
	lifecycle *lifecycle
}

func (w managedAppWorkers) StartServer(ctx context.Context, label string, spec apps.ServerSpec) (apps.ServerRunning, error) {
	if spec.Port < 1 || spec.Port > 65535 {
		return apps.ServerRunning{}, errors.New("app: invalid server port")
	}
	if err := apps.ProbePortAvailable(spec.Port); err != nil {
		return apps.ServerRunning{}, fmt.Errorf("daemon: probe app server port %d: %w", spec.Port, err)
	}
	svc, err := buildAppServerService(label, spec)
	if err != nil {
		return apps.ServerRunning{}, err
	}
	sessionID, upstream, err := w.demand.UpsertAppRoute(ctx, svc, uint16(spec.Port)) //nolint:gosec // range-checked 1..65535 above
	if err != nil {
		return apps.ServerRunning{}, err
	}
	return apps.ServerRunning{SessionID: sessionID, Upstream: upstream}, nil
}

func (w managedAppWorkers) StopServer(ctx context.Context, label string) error {
	return w.demand.RemoveAppRoute(ctx, meshserve.AppRouteName(label))
}

func (w managedAppWorkers) VerifyServer(ctx context.Context, label string, port int) (sockdiag.AttributedListener, error) {
	if port < 1 || port > 65535 {
		return sockdiag.AttributedListener{}, errors.New("app: invalid server port")
	}
	return w.demand.VerifyAppRoute(ctx, meshserve.AppRouteName(label), uint16(port))
}

func (w managedAppWorkers) RunSetup(ctx context.Context, label, command, cwd string, env []string) (string, error) {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	setupLabel := "app-setup " + label
	id, err := w.lifecycle.startLabelled(ctx, setupLabel, labelledCommand(shell, command), cwd, env)
	if err != nil {
		return "", fmt.Errorf("app: start setup worker: %w", err)
	}
	defer w.lifecycle.forgetLabelled(context.WithoutCancel(ctx), setupLabel, "")
	waitCtx, cancel := context.WithTimeout(ctx, appSetupTimeout)
	defer cancel()
	code, waitErr := waitForSessionExit(waitCtx, w.lifecycle, id)
	tailCtx, cancelTail := context.WithTimeout(context.WithoutCancel(ctx), demandOutputTimeout)
	tail := w.lifecycle.outputTail(tailCtx, id)
	cancelTail()
	if waitErr != nil {
		stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), demandStopTimeout)
		_ = w.lifecycle.stopSession(stopCtx, id)
		cancelStop()
		return tail, waitErr
	}
	if code != 0 {
		return tail, fmt.Errorf("setup exited with status %d", code)
	}
	return tail, nil
}

func waitForSessionExit(ctx context.Context, lc *lifecycle, id string) (int, error) {
	ticker := time.NewTicker(servedStopPoll)
	defer ticker.Stop()
	for {
		if exit, ended := lc.sessionExit(id); ended {
			if exit == nil {
				return -1, errors.New("app: setup worker ended without an exit status")
			}
			return *exit, nil
		}
		select {
		case <-ctx.Done():
			return -1, fmt.Errorf("app: wait for setup: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func buildAppServerService(label string, spec apps.ServerSpec) (meshserve.Service, error) {
	svc, err := meshserve.NormalizeRuntime(meshserve.Service{
		Name:   meshserve.AppRouteName(label),
		Kind:   meshserve.Proxy,
		Target: strconv.Itoa(spec.Port),
		Demand: &meshserve.Demand{
			Command:      spec.Command,
			Cwd:          spec.Cwd,
			Env:          spec.Env,
			ReadyTimeout: appReadyTimeout,
			KeepRunning:  true,
		},
	})
	if err != nil {
		return meshserve.Service{}, fmt.Errorf("daemon: normalize app server route %s: %w", label, err)
	}
	return svc, nil
}

func runLegacyAppCutover(ctx context.Context, store *storage.Store, lc *lifecycle, ownerID string, now time.Time) error {
	legacyWorkers, err := store.InspectLegacyAppWorkers(ctx)
	if err != nil {
		return fmt.Errorf("daemon: inspect legacy app workers: %w", err)
	}
	for _, w := range legacyWorkers {
		if w.Ended || w.ID == "" {
			continue
		}
		if err := stopVerifiedLegacyAppWorker(ctx, lc, w.ID); err != nil {
			return fmt.Errorf("daemon: stop legacy app worker %s: %w", w.ID, err)
		}
	}
	if _, err := store.ImportLegacyAppState(ctx, storage.LegacyAppImportOptions{
		LocalOwner: ownerID,
		Domains:    domainpolicy.Domains(),
		Now:        now,
	}); err != nil {
		return fmt.Errorf("daemon: import legacy app state: %w", err)
	}
	stopInterruptedAppSetupWorkers(ctx, lc)
	return nil
}

func stopInterruptedAppSetupWorkers(ctx context.Context, lc *lifecycle) {
	if lc == nil || lc.sessionsDir == "" {
		return
	}
	entries, err := os.ReadDir(lc.sessionsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		meta, err := worker.ReadMeta(filepath.Join(lc.sessionsDir, entry.Name()))
		if err != nil || !strings.HasPrefix(meta.Label, "app-setup ") {
			continue
		}
		if _, ended := lc.sessionExit(meta.ID); ended {
			continue
		}
		stopCtx, cancel := context.WithTimeout(ctx, demandStopTimeout)
		_ = lc.stopSession(stopCtx, meta.ID)
		cancel()
	}
}

func appServiceGuard(holder *apps.Holder) func(context.Context, meshserve.Service) (func(), error) {
	return func(ctx context.Context, service meshserve.Service) (func(), error) {
		ports := servicePorts(service)
		root := ""
		if service.Kind == meshserve.Static || service.Kind == meshserve.Files {
			root = service.Target
		}
		return holder.GuardService(ctx, ports, root)
	}
}

func proxyServicePort(target string) (int, bool) {
	if port, err := strconv.Atoi(target); err == nil && port > 0 {
		return port, true
	}
	parsed, err := url.Parse(target)
	if err != nil {
		return 0, false
	}
	port, err := strconv.Atoi(parsed.Port())
	return port, err == nil && port > 0
}

func servicePorts(service meshserve.Service) []int {
	var ports []int
	if service.Kind == meshserve.Proxy {
		if port, ok := proxyServicePort(service.Target); ok {
			ports = append(ports, port)
		}
	}
	for _, listen := range service.Listens {
		if listen.Public > 0 {
			ports = append(ports, int(listen.Public))
		}
		if listen.Upstream > 0 {
			ports = append(ports, int(listen.Upstream))
		}
	}
	return ports
}

func stopVerifiedLegacyAppWorker(ctx context.Context, lc *lifecycle, sessionID string) error {
	root, err := os.OpenRoot(lc.sessionsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open sessions dir: %w", err)
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile(paths.Owner(sessionID))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read legacy owner marker: %w", err)
	}
	if _, _, err := apps.ParseWorkerOwner(string(raw)); err != nil {
		// Never stop a session that does not carry a verified legacy app owner marker.
		return nil
	}
	stopCtx, cancel := context.WithTimeout(ctx, demandStopTimeout)
	defer cancel()
	if err := lc.stopSession(stopCtx, sessionID); err != nil {
		return err
	}
	_ = root.Remove(paths.Owner(sessionID))
	return nil
}

func restoreActiveAppServerRoutes(ctx context.Context, store *storage.Store, demand *demandManager) error {
	rows, err := store.ListApps(ctx)
	if err != nil {
		return fmt.Errorf("daemon: list active app server routes: %w", err)
	}
	var services []meshserve.Service
	for _, row := range rows {
		if row.Status != "active" || row.Kind != "server" {
			continue
		}
		var ws struct {
			Root    string   `json:"root"`
			Command string   `json:"command"`
			Port    int      `json:"port"`
			Env     []string `json:"env"`
		}
		if err := json.Unmarshal(row.WorkspaceJSON, &ws); err != nil || ws.Command == "" || ws.Port < 1024 || ws.Root == "" {
			continue
		}
		svc, err := buildAppServerService(row.Label, apps.ServerSpec{
			Command: ws.Command,
			Cwd:     ws.Root,
			Port:    ws.Port,
			Env:     apps.ServerEnvironment(ws.Port, ws.Root, ws.Env),
		})
		if err != nil {
			continue
		}
		services = append(services, svc)
	}
	demand.RestoreAppRoutes(services)
	return nil
}

func appDataRoot(configured, stateDir string) string {
	if configured != "" {
		return configured
	}
	if runtime.GOOS == "linux" {
		return "/work/mesh/apps"
	}
	return filepath.Join(stateDir, "apps-data")
}

func checkAppHosting(registry *meshserve.Registry) func(int, string) error {
	return func(port int, dataRoot string) error {
		for _, service := range registry.Services() {
			if port != 0 && serviceUsesPort(service, port) {
				return fmt.Errorf("app: port %d is already used by served route %s", port, service.Route())
			}
			if dataRoot != "" && serviceOverlapsRoot(service, dataRoot) {
				return fmt.Errorf("app: data root overlaps served route %s", service.Route())
			}
		}
		return nil
	}
}

func serviceUsesPort(service meshserve.Service, port int) bool {
	if service.Kind == meshserve.Proxy {
		if parsedPort, ok := proxyServicePort(service.Target); ok && parsedPort == port {
			return true
		}
	}
	for _, listen := range service.Listens {
		if int(listen.Public) == port || int(listen.Upstream) == port {
			return true
		}
	}
	return false
}

func serviceOverlapsRoot(service meshserve.Service, dataRoot string) bool {
	if service.Kind != meshserve.Static && service.Kind != meshserve.Files {
		return false
	}
	root, err := filepath.Abs(dataRoot)
	if err != nil {
		return false
	}
	target, err := filepath.Abs(service.Target)
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	return pathWithinDaemon(root, target) || pathWithinDaemon(target, root)
}

func pathWithinDaemon(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func runAppMaintenance(ctx context.Context, ready <-chan struct{}, holder *apps.Holder, reporter *errorReporter) {
	if holder == nil {
		return
	}
	select {
	case <-ready:
	case <-ctx.Done():
		return
	}
	ticker := time.NewTicker(appSweepInterval)
	defer ticker.Stop()
	for {
		if err := holder.Sweep(ctx); err != nil && ctx.Err() == nil {
			reporter.report(fmt.Errorf("daemon: sweep temporary apps: %w", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
