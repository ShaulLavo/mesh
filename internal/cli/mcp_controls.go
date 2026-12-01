package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/shaul/mesh/internal/agentapi"
	"github.com/shaul/mesh/internal/hostprofile"
	"github.com/shaul/mesh/internal/identity"
	"github.com/shaul/mesh/internal/machinename"
	meshmcp "github.com/shaul/mesh/internal/mcp"
	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/worker"
)

const (
	identityRequiredMessage = "This tool requires an application identity. Start mesh mcp --identity NAME after creating one with mesh mcp identity create NAME."
	// runReplyGrace allows for the host's hang-up grace and output drain plus one round trip.
	runReplyGrace = 5 * time.Second
)

type mcpControls struct {
	app      *application
	pool     *mcpHostPool
	caller   protocol.CallerCredential
	account  string
	hostBook mcpHostBook
}

func newMCPControls(app *application, pool *mcpHostPool, caller protocol.CallerCredential) *mcpControls {
	return &mcpControls{
		app:     app,
		pool:    pool,
		caller:  caller,
		account: currentAccountName(),
	}
}

func currentAccountName() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}

func (c *mcpControls) targetAccount(host HostRecord, info protocol.HostInfo) string {
	if info.Account != "" {
		return info.Account
	}
	if host.local {
		return c.account
	}
	return ""
}

func (c *mcpControls) targetMeta(host HostRecord, info protocol.HostInfo) *meshmcp.TargetMeta {
	return &meshmcp.TargetMeta{
		HostID:   host.ID,
		HostName: hostDisplayName(host, info),
		Account:  c.targetAccount(host, info),
	}
}

func (c *mcpControls) identityRequiredOutcome(operation, hostID string) meshmcp.CallOutcome {
	failure := agentapi.Fail(agentapi.UsageInvalid, operation, hostID, identityRequiredMessage).Err
	return failOutcome(operation, nil, failure)
}

func hostCapabilitiesFromInfo(info protocol.HostInfo) *agentapi.HostCapabilities {
	return &agentapi.HostCapabilities{
		ExecutionPipe:    info.ExecutionPipeSupported,
		ExecutionContext: info.ExecutionContextSupported,
		Files:            info.FilesSupported,
	}
}

func (c *mcpControls) ListHosts(ctx context.Context, req meshmcp.ListHostsRequest) (meshmcp.CallOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	reader, err := newAgentHostReader("hosts.list", false, req.Cached, c.app)
	if err != nil {
		return meshmcp.CallOutcome{}, err
	}
	hosts, err := LoadHosts()
	if err != nil {
		return meshmcp.CallOutcome{}, err
	}
	local, err := agentLocalHost(reader.state)
	if err != nil {
		return meshmcp.CallOutcome{}, err
	}
	hosts = agentHostsWithLocal(hosts, local)
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].ID < hosts[j].ID })
	results := collectMCPHosts(ctx, hosts, reader, c.pool)
	trusted := func(id string) bool { return identity.ProfileAdministrator(reader.state, local.ID, id) }
	fleet, _ := hostprofile.OpenFleetStore(reader.state).ReadReplica(trusted)
	now := c.app.dependencies.Now().UTC()
	data := agentapi.HostsData{
		ReceivedAt: now,
		Fleet:      contextDeclared(hostprofile.ContextReply{Fleet: hostprofile.FleetSection(fleet, true)}, agentapi.FreshnessLive, now).Fleet,
		Hosts:      make([]agentapi.HostSummary, len(results)),
	}
	diagnostics := []agentapi.Error{}
	for i, result := range results {
		data.Hosts[i] = result.host
		diagnostics = append(diagnostics, result.errors...)
	}
	if fleet.State == hostprofile.StateUnavailable {
		diagnostics = append(diagnostics, reader.diagnostic(errors.New(fleet.Problem), local.ID, agentapi.StateUnavailable))
	}
	if !req.Cached && local.ID != "" {
		if err := pruneAgentContext(ctx, reader, hosts); err != nil {
			diagnostics = append(diagnostics, reader.diagnostic(err, "", agentapi.StateUnavailable))
		}
	}
	status := agentapi.StatusOK
	if len(diagnostics) > 0 {
		status = agentapi.StatusPartial
	}
	return meshmcp.CallOutcome{
		Envelope: agentapi.Envelope{Operation: "hosts.list", Status: status, Data: data, Errors: diagnostics},
	}, nil
}

func collectMCPHosts(ctx context.Context, hosts []HostRecord, reader agentHostReader, pool *mcpHostPool) []agentHostRead {
	channel := make(chan indexedAgentHost, len(hosts))
	for i, host := range hosts {
		go func() { channel <- indexedAgentHost{index: i, result: readMCPHost(ctx, host, reader, pool)} }()
	}
	results := make([]agentHostRead, len(hosts))
	for range hosts {
		result := <-channel
		results[result.index] = result.result
	}
	return results
}

func readMCPHost(ctx context.Context, host HostRecord, reader agentHostReader, pool *mcpHostPool) agentHostRead {
	if host.local {
		return readMCPLocalHost(ctx, host, reader, pool)
	}
	cache := hostprofile.OpenContextCache(reader.state)
	entry, cacheErr := cache.Read(host.ID, host.MeshIdentity)
	result := reader.cachedResult(host, entry)
	if cacheErr != nil {
		result.errors = append(result.errors, reader.diagnostic(cacheErr, host.ID, agentapi.StateUnavailable))
	}
	if reader.cached {
		return reader.finish(result)
	}
	reply, info, err := pool.HostContext(ctx, host, reader.full)
	at := reader.now().UTC()
	var observation hostprofile.ContextObservation
	if info != nil {
		observation = hostObservation(*info)
		result.host.MachineName, result.host.NameShadowed = info.MachineName, machinename.ShadowedByCommand(info.MachineName)
		result.host.Reachability, result.host.Observed = agentReachable, agentObservation(&observation, at, agentapi.FreshnessLive)
		result.host.Capabilities = hostCapabilitiesFromInfo(*info)
		result.useful = true
	}
	if err != nil {
		if info == nil {
			result.host.Reachability = "unreachable"
		}
		result.errors = append(result.errors, reader.diagnostic(err, host.ID, agentapi.HostUnreachable))
		return reader.finish(result)
	}
	result.host.Declared = contextDeclared(reply, agentapi.FreshnessLive, at)
	result.liveAccess = true
	result.errors = append(result.errors, reader.contextProblems(reply, host.ID)...)
	reader.cacheLive(ctx, host, *info, hostprofile.CachedContext{HostID: host.ID, MeshIdentity: host.MeshIdentity, ReceivedAt: at, Observed: &observation, Context: reply}, &result)
	return reader.finish(result)
}

func readMCPLocalHost(ctx context.Context, host HostRecord, reader agentHostReader, pool *mcpHostPool) agentHostRead {
	result := agentHostRead{host: agentHostBase(host), useful: true}
	if host.ID == "" {
		result.host.Reachability = "uninitialized"
		result.errors = append(result.errors, reader.diagnostic(errors.New("This machine has no Mesh identity yet. Set up Mesh here first with mesh install."), "", agentapi.HostUninitialized))
		return result
	}
	trusted := func(id string) bool { return identity.ProfileAdministrator(reader.state, host.ID, id) }
	reply := hostprofile.ReadContext(reader.config, reader.state, host.ID, trusted, reader.full)
	result.host.Declared = contextDeclared(reply, agentapi.FreshnessLive, reader.now().UTC())
	result.errors = reader.contextProblems(reply, host.ID)
	if reader.cached {
		return result
	}
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	info, err := pool.HostInfo(probe, host)
	if err != nil {
		applyLocalProbeFailure(&result, host, reader, err)
		return result
	}
	if err := validateContextObservation(info); err != nil {
		result.errors = append(result.errors, reader.diagnostic(err, host.ID, agentapi.HostUnreachable))
		return result
	}
	observation := hostObservation(info)
	result.host.Observed = agentObservation(&observation, reader.now().UTC(), agentapi.FreshnessLive)
	result.host.Capabilities = hostCapabilitiesFromInfo(info)
	result.host.Reachability, result.liveAccess = agentReachable, true
	return result
}

func applyLocalProbeFailure(result *agentHostRead, host HostRecord, reader agentHostReader, err error) {
	at := reader.now().UTC()
	daemon := agentUnknown
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		daemon = "not-running"
	}
	result.host.Observed = &agentapi.Observed{Platform: release.CurrentPlatform().String(), Daemon: daemon, ObservedAt: at, Freshness: agentapi.FreshnessLive}
	result.host.Reachability = agentReachable
	if daemon == agentUnknown {
		result.errors = append(result.errors, reader.diagnostic(err, host.ID, agentapi.HostUnreachable))
	}
}

func (c *mcpControls) ListSessions(ctx context.Context, req meshmcp.ListSessionsRequest) (meshmcp.CallOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	cursor, err := parseAgentSessionCursor(req.Page)
	if err != nil {
		return meshmcp.CallOutcome{}, err
	}
	host, err := c.resolveSessionHost(ctx, req.Host)
	if err != nil {
		return meshmcp.CallOutcome{}, err
	}
	target := c.targetMeta(host, protocol.HostInfo{})
	if cursor != nil && cursor.HostID != host.ID {
		return failOutcome(agentSessionsList, target, agentapi.Usage(agentSessionsList, "page belongs to another host.").Err), nil
	}
	snapshot, err := c.loadSessions(ctx, host, agentSessionsList)
	if err != nil {
		return failOutcome(agentSessionsList, target, agentError(err, agentSessionsList, host.ID, agentapi.HostUnreachable)), nil
	}
	options := agentSessionOptions{host: req.Host, all: req.All, detail: req.Detail, limit: req.Limit, page: req.Page}
	page := agentSessionPage(host.ID, snapshot, options, cursor)
	return meshmcp.CallOutcome{Envelope: envelopeWithOp(agentSessionsList, agentSessionEnvelope(page, snapshot.errors)), Target: target}, nil
}

// Run serves mesh_run: one execution.run on the host's pooled connection and
// its single reply. Nothing is retried and nothing is kept.
func (c *mcpControls) Run(ctx context.Context, req meshmcp.RunRequest) (meshmcp.CallOutcome, error) {
	if c.caller == "" {
		return c.identityRequiredOutcome(meshmcp.RunOperation, req.Context.HostID), nil
	}
	host, err := c.resolveExactHostID(req.Context.HostID)
	if err != nil {
		return meshmcp.CallOutcome{}, err
	}
	control := meshmcp.RunControl(req)
	control.Caller = c.caller
	target := &meshmcp.TargetMeta{HostID: host.ID, HostName: HostLabel(host), ContextID: req.Context.String()}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutMS)*time.Millisecond+runReplyGrace)
	defer cancel()
	resp, info, err := c.pool.ExchangeRun(runCtx, host, control)
	if info.ID != "" {
		target = c.targetMeta(host, info)
		target.ContextID = req.Context.String()
	}
	if err != nil {
		return runTransportFailure(err, host.ID, target), nil
	}
	if resp.Type == protocol.TypeError {
		failure := agentapi.Fail(controlAgentCode(resp.ErrorCode), meshmcp.RunOperation, host.ID, resp.Message).Err
		return failOutcome(meshmcp.RunOperation, target, failure), nil
	}
	target.Cwd = resp.ExecutionRun.Cwd
	return okOutcome(meshmcp.RunOperation, target, meshmcp.BuildRunResult(resp.ExecutionRun, *target)), nil
}

// runTransportFailure says nothing ran only when the request provably never
// left; every later failure leaves the outcome unknown.
func runTransportFailure(err error, hostID string, target *meshmcp.TargetMeta) meshmcp.CallOutcome {
	if errors.Is(err, errRunPoolFull) {
		return failOutcome(meshmcp.RunOperation, target, agentapi.Fail(agentapi.ResourceLimit, meshmcp.RunOperation, hostID, "Every mesh_run slot for this host is busy; nothing ran.").Err)
	}
	if isPreDispatchError(err) || errors.Is(err, transport.ErrDestinationIdentityMismatch) || errors.Is(err, transport.ErrAuthentication) {
		return failOutcome(meshmcp.RunOperation, target, agentError(err, meshmcp.RunOperation, hostID, agentapi.HostUnreachable))
	}
	msg := fmt.Sprintf("The command may or may not have run (%v).", err)
	return failOutcome(meshmcp.RunOperation, target, agentapi.Fail(agentapi.RequestOutcomeUnknown, meshmcp.RunOperation, hostID, msg).Err)
}

func (c *mcpControls) ListJobs(ctx context.Context, req meshmcp.ListJobsRequest) (meshmcp.CallOutcome, error) {
	if req.Context != nil && c.caller == "" {
		return c.identityRequiredOutcome("jobs.list", req.Context.HostID), nil
	}
	callCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	host, err := c.resolveJobScopeHost(callCtx, req.Host, req.Context)
	if err != nil {
		return meshmcp.CallOutcome{}, err
	}
	control := protocol.Control{
		Type:               protocol.TypeExecutionList,
		ExecutionListAll:   req.All,
		ExecutionListLimit: req.Limit,
		Cursor:             req.Page,
	}
	c.attachCaller(&control, req.Context)
	response, info, err := c.pool.ExchangeShort(callCtx, host, control)
	target := c.targetMeta(host, info)
	if req.Context != nil {
		target.ContextID = req.Context.String()
	}
	if err != nil {
		return failOutcome("jobs.list", target, agentError(err, "jobs.list", host.ID, agentapi.HostUnreachable)), nil
	}
	if response.Type == protocol.TypeError {
		return failOutcome("jobs.list", target, agentapi.Fail(controlAgentCode(response.ErrorCode), "jobs.list", host.ID, response.Message).Err), nil
	}
	if response.Type != protocol.TypeExecutionListed {
		return failOutcome("jobs.list", target, agentapi.Fail(agentapi.InternalError, "jobs.list", host.ID, "host did not return an execution job list").Err), nil
	}
	data := buildExecutionJobListPage(host.ID, response.ExecutionReceipts, response.ExecutionNextPage)
	return okOutcome("jobs.list", target, data), nil
}

func (c *mcpControls) attachCaller(control *protocol.Control, ctxRef *meshmcp.ContextRef) {
	if c.caller != "" {
		control.Caller = c.caller
	}
	if ctxRef != nil {
		control.ExecutionContext = &protocol.ExecutionContextRequest{ContextID: ctxRef.ContextID}
	}
}

func buildExecutionJobListPage(hostID string, receipts []protocol.ExecutionReceipt, nextPage *string) meshmcp.JobListData {
	items := make([]meshmcp.JobListItem, 0, len(receipts))
	for i := range receipts {
		rec, err := agentExecutionReceipt(&receipts[i], hostID, "")
		if err != nil {
			continue
		}
		handle, err := meshmcp.FormatJobHandle(rec.HostID, rec.SessionID, rec.Instance)
		if err != nil {
			continue
		}
		items = append(items, jobListItemFromReceipt(handle, rec))
	}
	return meshmcp.JobListData{
		HostID:    hostID,
		Freshness: agentapi.FreshnessLive,
		Jobs:      items,
		NextPage:  nextPage,
	}
}

func jobListItemFromReceipt(handle string, rec *agentapi.ExecutionReceipt) meshmcp.JobListItem {
	var exitCode *int
	if rec.Result != nil && rec.Result.Termination.Code != nil {
		code := *rec.Result.Termination.Code
		exitCode = &code
	}
	var contextHandle string
	if rec.ContextID != "" {
		contextHandle = protocol.ContextHandle(rec.HostID, rec.ContextID)
	}
	return meshmcp.JobListItem{
		Job:       handle,
		HostID:    rec.HostID,
		SessionID: rec.SessionID,
		Instance:  rec.Instance,
		ContextID: contextHandle,
		State:     meshmcp.JobStateFromReceipt(rec),
		CreatedAt: rec.CreatedAt,
		ExitCode:  exitCode,
		Cwd:       rec.Cwd,
	}
}

func (c *mcpControls) resolveJobScopeHost(ctx context.Context, hostArg string, ctxRef *meshmcp.ContextRef) (HostRecord, error) {
	if ctxRef != nil {
		return c.resolveExactHostID(ctxRef.HostID)
	}
	return c.resolveSessionHost(ctx, hostArg)
}

func (c *mcpControls) resolveExactHostID(hostID string) (HostRecord, error) {
	hosts, err := c.hostBook.loadWithLocal()
	if err != nil {
		return HostRecord{}, err
	}
	for _, host := range hosts {
		if host.ID != "" && host.ID == hostID {
			return host, nil
		}
	}
	return HostRecord{}, agentapi.Fail(agentapi.HostUnknown, "", hostID, "No configured host has this exact host ID.")
}

func (c *mcpControls) resolveSessionHost(ctx context.Context, value string) (HostRecord, error) {
	hosts, err := c.hostBook.loadConfigured()
	if err != nil {
		return HostRecord{}, err
	}
	return resolveAgentHostWith(ctx, value, hosts, false, c.pool.HostInfo)
}

type fileStatKey struct {
	exists    bool
	mode      os.FileMode
	size      int64
	mtimeNano int64
	dev       uint64
	ino       uint64
}

type pathStatEntry struct {
	path string
	stat fileStatKey
}

// mcpHostBook caches the canonical LoadHosts() + agentLocalHost() result across
// warm MCP tool calls, validating every backing config/state path via Lstat on
// each call so any edit, permission change, or malformed file immediately forces
// a fresh canonical load and preserves exact validation and error ordering.
type mcpHostBook struct {
	mu         sync.Mutex
	valid      bool
	configPath string
	stateDir   string
	stats      []pathStatEntry
	configured []HostRecord
	withLocal  []HostRecord
}

func (b *mcpHostBook) loadWithLocal() ([]HostRecord, error) {
	_, withLocal, err := b.load()
	return withLocal, err
}

func (b *mcpHostBook) loadConfigured() ([]HostRecord, error) {
	configured, _, err := b.load()
	return configured, err
}

func (b *mcpHostBook) load() ([]HostRecord, []HostRecord, error) {
	configPath, err := ConfigPath()
	if err != nil {
		return nil, nil, err
	}
	stateDir, err := paths.StateDirPath()
	if err != nil {
		return nil, nil, fmt.Errorf("locate passive target state: %w", err)
	}
	if configured, withLocal, ok := b.tryCached(configPath, stateDir); ok {
		return configured, withLocal, nil
	}
	basePaths := hostBookBasePaths(configPath, stateDir)
	beforeStats, statsOK := statPaths(basePaths)
	hosts, err := LoadHosts()
	if err != nil {
		b.invalidate()
		return nil, nil, err
	}
	local, err := agentLocalHost(stateDir)
	if err != nil {
		b.invalidate()
		return nil, nil, err
	}
	configured := append([]HostRecord(nil), hosts...)
	withLocal := append([]HostRecord(nil), hosts...)
	if local.ID != "" {
		withLocal = agentHostsWithLocal(withLocal, local)
	}
	if statsOK {
		b.store(configPath, stateDir, basePaths, beforeStats, configured, withLocal)
	}
	return configured, withLocal, nil
}

func (b *mcpHostBook) tryCached(configPath, stateDir string) ([]HostRecord, []HostRecord, bool) {
	b.mu.Lock()
	if !b.valid || b.configPath != configPath || b.stateDir != stateDir {
		b.mu.Unlock()
		return nil, nil, false
	}
	stats := b.stats
	configured := b.configured
	withLocal := b.withLocal
	b.mu.Unlock()
	if !statsUnchanged(stats) {
		return nil, nil, false
	}
	return configured, withLocal, true
}

func (b *mcpHostBook) store(configPath, stateDir string, basePaths []string, beforeStats []pathStatEntry, configured, withLocal []HostRecord) {
	claimPaths := hostBookClaimPaths(filepath.Dir(configPath), configured)
	claimStats, ok := statPaths(claimPaths)
	if !ok {
		return
	}
	afterBase, ok := statPaths(basePaths)
	if !ok || !pathStatsEqual(beforeStats, afterBase) {
		return
	}
	allStats := make([]pathStatEntry, 0, len(beforeStats)+len(claimStats))
	allStats = append(allStats, beforeStats...)
	allStats = append(allStats, claimStats...)
	b.mu.Lock()
	b.valid = true
	b.configPath = configPath
	b.stateDir = stateDir
	b.stats = allStats
	b.configured = configured
	b.withLocal = withLocal
	b.mu.Unlock()
}

func (b *mcpHostBook) invalidate() {
	b.mu.Lock()
	b.valid = false
	b.stats = nil
	b.configured = nil
	b.withLocal = nil
	b.mu.Unlock()
}

func hostBookBasePaths(configPath, stateDir string) []string {
	configDir := filepath.Dir(configPath)
	return []string{
		configDir,
		configPath,
		filepath.Join(configDir, "connection-sharing.json"),
		filepath.Join(configDir, "machine-names"),
		stateDir,
		filepath.Join(stateDir, "identity.key"),
		filepath.Join(stateDir, "machine-name.json"),
	}
}

func hostBookClaimPaths(configDir string, hosts []HostRecord) []string {
	if len(hosts) == 0 {
		return nil
	}
	out := make([]string, 0, len(hosts))
	for _, host := range hosts {
		if host.ID == "" {
			continue
		}
		out = append(out, filepath.Join(configDir, "machine-names", host.ID+".json"))
	}
	return out
}

func statPaths(pathsList []string) ([]pathStatEntry, bool) {
	entries := make([]pathStatEntry, len(pathsList))
	for i, path := range pathsList {
		key, ok := lstatFingerprint(path)
		if !ok {
			return nil, false
		}
		entries[i] = pathStatEntry{path: path, stat: key}
	}
	return entries, true
}

func statsUnchanged(entries []pathStatEntry) bool {
	for _, entry := range entries {
		key, ok := lstatFingerprint(entry.path)
		if !ok || key != entry.stat {
			return false
		}
	}
	return true
}

func pathStatsEqual(a, b []pathStatEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func lstatFingerprint(path string) (fileStatKey, bool) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileStatKey{exists: false}, true
	}
	if err != nil {
		return fileStatKey{}, false
	}
	// Never cache through symlinks: edits to a symlink target do not change the
	// symlink's own Lstat metadata, so fall back directly to canonical loading.
	if info.Mode()&os.ModeSymlink != 0 {
		return fileStatKey{}, false
	}
	key := fileStatKey{
		exists:    true,
		mode:      info.Mode(),
		size:      info.Size(),
		mtimeNano: info.ModTime().UnixNano(),
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		key.dev = uint64(st.Dev) //nolint:gosec // kernel device ID used only for equality comparison
		key.ino = st.Ino
	}
	return key, true
}

func (c *mcpControls) loadSessions(ctx context.Context, host HostRecord, operation string) (agentSessionSnapshot, error) {
	if host.local {
		rows, err := listAgentLocalSessions(ctx, host)
		if err != nil {
			return agentSessionSnapshot{}, err
		}
		return agentSessionSnapshot{rows: liveAgentSessionRows(localPersonSessions(rows)), freshness: agentapi.FreshnessLive}, nil
	}
	return c.app.loadAgentRemoteSessionsBy(ctx, host, operation, c.listRemoteSessions)
}

func (c *mcpControls) listRemoteSessions(ctx context.Context, host HostRecord) ([]protocol.SessionInfo, error) {
	response, _, err := c.pool.ExchangeShort(ctx, host, protocol.Control{Type: protocol.TypeList, Lean: true, HumanSessionOnly: true})
	if err != nil {
		return nil, err
	}
	if response.Type == protocol.TypeError {
		return nil, daemonResponseError("session list", response.Message, response.ErrorCode)
	}
	if response.Type != protocol.TypeListed {
		return nil, errors.New("host returned an unexpected session-list response")
	}
	if err := validateAgentSessionRows(host.ID, response.Sessions); err != nil {
		return nil, err
	}
	return response.Sessions, nil
}

func hostDisplayName(host HostRecord, info protocol.HostInfo) string {
	if info.MachineName != "" {
		return info.MachineName
	}
	return host.MachineName
}

func okOutcome(operation string, target *meshmcp.TargetMeta, data any) meshmcp.CallOutcome {
	return meshmcp.CallOutcome{
		Envelope: agentapi.Envelope{Operation: operation, Status: agentapi.StatusOK, Data: data, Errors: []agentapi.Error{}},
		Target:   target,
	}
}

func failOutcome(operation string, target *meshmcp.TargetMeta, err agentapi.Error) meshmcp.CallOutcome {
	return meshmcp.CallOutcome{
		Envelope: agentapi.Envelope{Operation: operation, Status: agentapi.StatusError, Errors: []agentapi.Error{err}},
		Target:   target,
		IsError:  true,
	}
}

func envelopeWithOp(operation string, envelope agentapi.Envelope) agentapi.Envelope {
	envelope.Operation = operation
	return envelope
}

func localPersonSession(id string) bool {
	state, err := paths.StateDirPath()
	if err != nil {
		return false
	}
	if parsed, err := session.ParseID(id); err != nil || parsed != id {
		return false
	}
	return worker.PersonSession(filepath.Join(state, "s", id))
}

func localPersonSessions(rows []protocol.SessionInfo) []protocol.SessionInfo {
	kept := make([]protocol.SessionInfo, 0, len(rows))
	for _, row := range rows {
		if localPersonSession(row.ID) {
			kept = append(kept, row)
		}
	}
	return kept
}
