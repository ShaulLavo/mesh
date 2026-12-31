// Package tui implements Mesh's interactive host and session picker.
package tui

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/privacy"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
)

type screen uint8

const (
	hostScreen screen = iota
	sessionScreen
)

type host struct {
	record      cli.HostRecord
	id          string
	machineName string
	route       string
	stale       bool
	// unconfirmed marks rows this screen shows before its first refresh.
	unconfirmed bool
	nameStale   bool
	local       bool
	sessions    []session
	served      []servedWebsite
	servedKnown bool
	servedStale bool
}

// cached reports rows that cannot carry a choice to take over or recover.
func (h host) cached() bool { return h.stale || h.unconfirmed }

type servedWebsite struct {
	route  string
	state  string
	row    cli.ServiceCatalogRow
	name   string
	url    string
	health string
	stale  bool
}

type session struct {
	id                     string
	state                  string
	command                []string
	cwd                    string
	createdAt              time.Time
	lastActiveAt           time.Time
	recovery               *recovery.Record
	recoveryDetailsOmitted bool
	recoveryPending        bool
	recoveryError          string
	agentStatus            string
	replacementID          string
	recoveredFrom          string
	previousAttempt        bool
	// hibernation marks an exited agent session that resumes on selection.
	hibernation *recovery.Hibernation
	// uncertain marks a session its host can call neither running nor over.
	uncertain bool
}

type selection interface{ pickerSelection() }

type cancelSelection struct{}

func (cancelSelection) pickerSelection() {}

type attachSelection struct {
	hostID         string
	sessionID      string
	relaunch       bool
	takeOver       bool
	recoveryAction recovery.Action
}

func (attachSelection) pickerSelection() {}

type newSelection struct {
	hostID string
	local  bool
}

func (newSelection) pickerSelection() {}

type resumeSelection struct{ hostID string }

func (resumeSelection) pickerSelection() {}

type wakeSelection struct{ hostID string }

type initialSessionRefreshMsg struct{}

func (wakeSelection) pickerSelection() {}

type model struct {
	privacy      *privacy.Mask
	hosts        []host
	screen       screen
	selectedHost int
	list         list.Model
	selection    selection
	now          time.Time
	width        int
	height       int
	notice       string
	// openNotice says why the picker opened again. It outlives the first refresh.
	openNotice         string
	styles             pickerStyles
	ctx                context.Context
	inspect            cli.PickerInspectFunc
	refresh            cli.PickerRefreshFunc
	act                cli.PickerSessionActionFunc
	inspection         inspectionState
	summaries          map[inspectionTarget]sessionLiveSummary
	sessionAction      sessionActionState
	inspectSeq         uint64
	summarySeq         uint64
	actionSeq          uint64
	refreshEpoch       uint64
	catalogEpoch       uint64
	fullPreview        bool
	containingSessions map[containingSessionKey]containingSessionState
	cancelInspect      context.CancelFunc
	cancelSummary      context.CancelFunc
	cancelRefresh      context.CancelFunc
	cancelAction       context.CancelFunc
	refreshOnInit      bool
	loadHosts          func(context.Context) ([]cli.HostSessions, error)
	watchServices      cli.PickerServicesWatchFunc
	serviceAct         cli.PickerServiceActionFunc
	serviceFeedback    map[serviceTarget]string
	pendingService     *cli.PickerServiceActionRequest
	serviceInvalid     bool
	serviceObservation uint64
	containingPath     []protocol.SessionIdentity
}

const (
	defaultWidth  = 80
	defaultHeight = 24
	frameRows     = 5
)

func newModel(hosts []host, now time.Time) model {
	return newInspectingModel(context.Background(), hosts, nil, now)
}

func newInspectingModel(ctx context.Context, hosts []host, inspect cli.PickerInspectFunc, now time.Time) model {
	if ctx == nil {
		ctx = context.Background()
	}
	styles := newPickerStyles()
	items := hostItems(hosts)
	browser := list.New(items, hostDelegate{styles: styles}, defaultWidth, defaultHeight-frameRows)
	configureList(&browser)
	browser.SetStatusBarItemName("host", "hosts")
	return model{
		hosts:              cloneHosts(hosts),
		list:               browser,
		now:                now,
		width:              defaultWidth,
		height:             defaultHeight,
		styles:             styles,
		ctx:                ctx,
		inspect:            inspect,
		summaries:          make(map[inspectionTarget]sessionLiveSummary),
		containingSessions: make(map[containingSessionKey]containingSessionState),
		serviceFeedback:    make(map[serviceTarget]string),
	}
}

func configureList(browser *list.Model) {
	browser.SetFilteringEnabled(false)
	browser.SetShowTitle(false)
	browser.SetShowFilter(false)
	browser.SetShowStatusBar(false)
	browser.SetShowPagination(false)
	browser.SetShowHelp(false)
	browser.DisableQuitKeybindings()
	browser.InfiniteScrolling = true
}

func cloneHosts(hosts []host) []host {
	cloned := make([]host, len(hosts))
	for index, current := range hosts {
		current.sessions = append([]session(nil), current.sessions...)
		current.served = append([]servedWebsite(nil), current.served...)
		for sessionIndex := range current.sessions {
			current.sessions[sessionIndex].command = append([]string(nil), current.sessions[sessionIndex].command...)
			current.sessions[sessionIndex].recovery = cloneRecovery(current.sessions[sessionIndex].recovery)
		}
		cloned[index] = current
	}
	return cloned
}

func (m model) Init() tea.Cmd {
	var refresh tea.Cmd
	if m.refreshOnInit {
		refresh = func() tea.Msg { return initialSessionRefreshMsg{} }
	}
	return tea.Batch(refresh, m.loadHostCatalog())
}

func (m model) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch message := message.(type) {
	case tea.WindowSizeMsg:
		m.width = max(1, message.Width)
		m.height = max(1, message.Height)
		m.resizeList()
		if m.screen == sessionScreen {
			startCatalog := m.refreshOnInit
			m.refreshOnInit = false
			if startCatalog {
				return m, m.restartSessionScreenLoops()
			}
			return m, m.restartInspectionLoop()
		}
		return m, nil
	case initialSessionRefreshMsg:
		if !m.refreshOnInit || m.screen != sessionScreen {
			return m, nil
		}
		m.refreshOnInit = false
		return m, m.restartSessionScreenLoops()
	case tea.KeyPressMsg:
		if handled, command := m.handleKey(message); handled {
			if m.selection != nil && command == nil {
				command = tea.Quit
			}
			if m.selection != nil {
				m.invalidateSessionScreenLoops()
			}
			return m, command
		}
	case inspectionResultMsg:
		return m.applyInspection(message), nil
	case sessionSummariesResultMsg:
		return m.applySessionSummaries(message), nil
	case catalogRefreshResultMsg:
		return m.applyCatalogRefresh(message)
	case hostCatalogLoadedMsg:
		return m.applyLoadedHosts(message)
	case sessionActionResultMsg:
		return m.applySessionAction(message)
	case pickerServicesMsg:
		return m.applyServices(cli.PickerServicesUpdate(message))
	case serviceActionResultMsg:
		return m.applyServiceAction(message), nil
	case pickerServicesFailedMsg:
		m.notice = "Services unavailable: " + message.err.Error()
		return m, nil
	case catalogRefreshTickMsg:
		if m.screen != sessionScreen || message.epoch != m.catalogEpoch {
			return m, nil
		}
		m.now = message.at
		m.refreshSessionDelegate()
		return m, m.refreshSelectedHost(message.epoch)
	case inspectionTickMsg:
		if m.screen != sessionScreen || message.epoch != m.refreshEpoch {
			return m, nil
		}
		m.now = message.at
		m.refreshSessionDelegate()
		inspect := m.inspectSelected()
		summaries := m.inspectVisibleSessionSummaries()
		return m, tea.Batch(inspect, summaries, m.scheduleInspectionTick(message.epoch))
	}

	beforeMain := mainItemKey(m.list.SelectedItem())
	before := m.selectedSessionID()
	updated, command := m.list.Update(message)
	m.list = updated
	if m.screen == hostScreen && mainItemKey(m.list.SelectedItem()) != beforeMain {
		m.notice = ""
		delete(m.serviceFeedback, beforeMain)
		m.resizeList()
	}
	if m.screen == sessionScreen && m.selectedSessionID() != before {
		m.openNotice = ""
		if !sessionActionBusy(m.sessionAction) {
			m.notice = ""
			if m.sessionAction.phase == sessionActionFailed {
				m.sessionAction = sessionActionState{}
			}
		}
		m.fullPreview = false
		command = tea.Batch(command, m.restartInspectionLoop())
	}
	return m, command
}

func (m *model) handleKey(key tea.KeyPressMsg) (bool, tea.Cmd) {
	if m.screen == hostScreen {
		if handled, command := m.handleServiceKey(key); handled {
			return true, command
		}
	}
	if sessionActionBusy(m.sessionAction) {
		switch key.String() {
		case "enter", "n", "r", "k", "x", "w", "s", "c", "a":
			if m.notice == "" {
				m.notice = sessionActionNotice(m.sessionAction)
			}
			return true, nil
		}
	}
	switch key.String() {
	case "s", "c", "a":
		return m.selectRecoveryAction(key.String())
	case "ctrl+c", "q":
		m.selection = cancelSelection{}
		return true, tea.Quit
	case "esc":
		if m.screen == sessionScreen {
			if m.fullPreview {
				m.fullPreview = false
				return true, nil
			}
			m.showHosts()
			return true, nil
		}
		m.selection = cancelSelection{}
		return true, tea.Quit
	case "enter":
		if m.screen == hostScreen {
			return true, m.showSessions()
		}
		m.attachSelected()
		if m.selection != nil {
			return true, tea.Quit
		}
		return true, nil
	case "space":
		if m.screen == sessionScreen {
			if _, _, ok := m.currentSession(); ok {
				m.fullPreview = !m.fullPreview
			}
			return true, nil
		}
	case "n":
		if m.screen == sessionScreen {
			if m.fullPreview {
				return true, nil
			}
			current := m.currentHost()
			if current.stale {
				m.notice = current.machineName + " is offline; wake it first"
				return true, nil
			}
			m.selection = newSelection{hostID: current.id, local: current.local}
			return true, tea.Quit
		}
	case "r":
		if m.screen == sessionScreen {
			if m.fullPreview {
				return true, nil
			}
			current := m.currentHost()
			switch {
			case current.stale:
				m.notice = current.machineName + " is offline; wake it first"
			case activeSessions(current.sessions) == 0:
				m.notice = current.machineName + " has no active sessions"
			default:
				m.selection = resumeSelection{hostID: current.id}
				return true, tea.Quit
			}
			return true, nil
		}
	case "k":
		if m.screen == sessionScreen {
			if m.fullPreview {
				return true, nil
			}
			current, session, ok := m.currentSession()
			if !ok {
				return true, nil
			}
			if current.stale {
				m.notice = current.machineName + " is offline; wake it first"
				return true, nil
			}
			if session.state != "running" && session.state != "detached" {
				m.notice = session.id + " is already " + session.state
				return true, nil
			}
			return true, m.startSessionAction(cli.PickerKillSession)
		}
	case "x":
		if m.screen == sessionScreen {
			if m.fullPreview {
				return true, nil
			}
			current, session, ok := m.currentSession()
			if !ok {
				return true, nil
			}
			if current.stale {
				m.notice = current.machineName + " is offline; wake it first"
				return true, nil
			}
			if session.state == "running" || session.state == "detached" {
				m.notice = "End session " + session.id + " with k before forgetting it."
				return true, nil
			}
			return true, m.startSessionAction(cli.PickerRemoveSession)
		}
	case "w":
		if m.screen == sessionScreen {
			if m.fullPreview {
				return true, nil
			}
			current := m.currentHost()
			if current.stale {
				m.selection = wakeSelection{hostID: current.id}
				return true, tea.Quit
			}
			m.notice = current.machineName + " is already online"
			return true, nil
		}
	}
	if m.screen == sessionScreen && m.fullPreview {
		return true, nil
	}
	return false, nil
}

func (m *model) showSessions() tea.Cmd {
	selected, ok := m.list.SelectedItem().(hostItem)
	if !ok {
		return nil
	}
	m.refreshOnInit = false
	m.enterSessions(selected.index)
	// These rows are as old as the last visit or the start of the picker.
	m.hosts[selected.index].unconfirmed = m.refresh != nil
	return m.restartSessionScreenLoops()
}

func (m *model) enterSessions(hostIndex int) {
	m.selectedHost = hostIndex
	m.hosts[hostIndex].sessions = orderSessionsByActivity(m.hosts[hostIndex].sessions)
	m.screen = sessionScreen
	m.notice, m.openNotice = "", ""
	m.list.SetDelegate(sessionDelegate{styles: m.styles, now: m.now, privacy: m.privacy})
	m.list.SetStatusBarItemName("session", "sessions")
	_ = m.list.SetItems(sessionItems(m.currentHost().sessions))
	m.list.ResetSelected()
	m.fullPreview = false
	m.resizeList()
	if len(m.currentHost().sessions) > 0 {
		m.inspection = inspectionState{kind: inspectionLoading}
	} else {
		m.inspection = inspectionState{kind: inspectionUnavailable, problem: "No session is selected."}
	}
}

func (m *model) openHostSessions(hostID string) {
	for index := range m.hosts {
		if m.hosts[index].id != hostID {
			continue
		}
		m.list.Select(index)
		m.enterSessions(index)
		m.refreshOnInit = true
		return
	}
}

func (m *model) showHosts() {
	m.invalidateSessionScreenLoops()
	m.refreshOnInit = false
	m.screen = hostScreen
	m.notice = ""
	m.fullPreview = false
	m.inspection = inspectionState{}
	m.list.SetDelegate(hostDelegate{styles: m.styles, privacy: m.privacy})
	m.list.SetStatusBarItemName("host", "hosts")
	_ = m.list.SetItems(hostItems(m.hosts))
	m.list.Select(m.selectedHost)
	m.refreshMainDelegate()
	m.resizeList()
}

func (m *model) attachSelected() {
	selected, ok := m.list.SelectedItem().(sessionItem)
	if !ok {
		return
	}
	if selected.session.state != "running" && selected.session.state != "detached" && !endedSession(selected.session) {
		m.notice = fmt.Sprintf("%s is %s; use mesh logs %s", selected.session.id, selected.session.state, selected.session.id)
		return
	}
	if m.currentHost().cached() {
		// The row may be out of date. Takeover and recovery need a live one.
		m.selection = attachSelection{hostID: m.currentHost().id, sessionID: selected.session.id}
		return
	}
	m.selection = attachSelection{
		hostID: m.currentHost().id, sessionID: selected.session.id,
		relaunch: endedSession(selected.session), takeOver: m.selectedSessionAttached(),
	}
}

func (m model) currentHost() host {
	return m.hosts[m.selectedHost]
}

func (m model) View() tea.View {
	if m.screen == sessionScreen {
		return m.sessionView()
	}
	header, subtitle, footer := m.chrome()
	lines := []string{header, subtitle}
	lines = append(lines, "", m.mainListView(), footer)
	content := strings.Join(lines, "\n")
	view := tea.NewView(content)
	view.AltScreen = true
	view.WindowTitle = "Mesh"
	return view
}

func (m model) chrome() (string, string, string) {
	if m.screen == hostScreen {
		return m.mainChrome()
	}

	current := m.currentHost()
	breadcrumb := m.styles.title.Render("mesh") + m.styles.muted.Render(" › ") + m.styles.accent.Render(safeText(m.privacy.Value("host", current.machineName)))
	if route := safeText(m.privacy.Value("route", current.route)); route != "" && route != safeText(m.privacy.Value("host", current.machineName)) {
		breadcrumb += m.styles.muted.Render("  " + route)
	}
	header := justify(breadcrumb, m.hostStatus(current), m.width)
	subtitle := m.styles.muted.Render("Choose a session, or start another one.")
	if current.nameStale {
		subtitle = m.styles.muted.Render("Last known machine name. Actions use the exact host ID.")
	}
	if current.stale {
		subtitle = m.styles.muted.Render("Cached sessions may be stale. Wake the host before starting work.")
	}
	if m.notice != "" {
		subtitle = m.styles.warning.Render(safeText(m.privacy.Value("notice", m.notice)))
	}
	return truncate(header, m.width), truncate(subtitle, m.width), truncate(m.footer(current), m.width)
}

// hostStatus is the right-aligned half of the session header: liveness first,
// then how much is going on, so a glance says whether attaching will work.
func (m model) hostStatus(current host) string {
	parts := []string{m.styles.live.Render("●") + m.styles.muted.Render(" online"), m.styles.muted.Render(fmt.Sprintf("%d active", activeSessions(current.sessions)))}
	if current.unconfirmed {
		parts = []string{m.styles.muted.Render("refreshing…  ·  cached")}
	}
	if current.stale {
		parts = []string{m.styles.warning.Render("▲ offline  ·  cached")}
	}
	if m.refresh != nil {
		parts = append(parts, m.styles.muted.Render(servedSummary(current)))
	}
	return strings.Join(parts, m.styles.muted.Render("  ·  "))
}

func (m model) footer(current host) string {
	action := "attach"
	if _, selected, ok := m.currentSession(); ok {
		if m.selectedSessionAttached() {
			action = "take over"
		}
		if endedSession(selected) {
			action = recoveryActionLabel(selected)
		}
	}
	if current.cached() {
		action = "try attach"
	}
	busy := sessionActionBusy(m.sessionAction)
	if m.fullPreview {
		hints := []hint{{"space", "details"}, {"enter", action}, {"esc", "details"}}
		if busy {
			hints = []hint{{"space", "details"}, {"", "session update in progress"}, {"esc", "details"}}
		}
		return m.styles.hints(hints...)
	}
	if busy {
		return m.styles.hints(hint{"↑/↓", "browse"}, hint{"space", "screen"}, hint{"", "session update in progress"}, hint{"esc", "cancel"})
	}
	if current.stale {
		return m.styles.hints(hint{"↑/↓", ""}, hint{"enter", action}, hint{"space", "screen"}, hint{"w", "wake"}, hint{"esc", "hosts"})
	}
	if _, selected, ok := m.currentSession(); ok && !current.unconfirmed && endedSession(selected) {
		return m.recoveryHints(selected, action)
	}
	if _, selected, ok := m.currentSession(); ok && !current.unconfirmed && canResumeAgent(selected) {
		return m.styles.hints(hint{"enter", action}, hint{"a", "Resume conversation"}, hint{"space", "screen"}, hint{"n", "new"}, hint{"esc", "hosts"})
	}
	return m.styles.hints(
		hint{"↑/↓", ""}, hint{"enter", action}, hint{"space", "screen"},
		hint{"n", "new"}, hint{"r", "resume"}, hint{"k", "end"}, hint{"x", forgetLabel}, hint{"esc", "hosts"},
	)
}

func truncate(value string, width int) string {
	return ansi.Truncate(value, max(1, width), "…")
}

// cell fits text into a fixed column so rows line up regardless of how long
// each value is. Styled text is fine: widths ignore escape sequences.
func cell(text string, width int) string {
	if width <= 0 {
		return ""
	}
	text = ansi.Truncate(text, width, "…")
	return text + strings.Repeat(" ", max(0, width-ansi.StringWidth(text)))
}

func justify(left, right string, width int) string {
	gap := width - ansi.StringWidth(left) - ansi.StringWidth(right)
	if gap < 2 {
		return truncate(left+"  "+right, width)
	}
	return left + strings.Repeat(" ", gap) + right
}

func count(quantity int, noun string) string {
	if quantity == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", quantity, noun)
}

func activeSessions(sessions []session) int {
	total := 0
	for _, current := range sessions {
		if current.state == "running" || current.state == "detached" {
			total++
		}
	}
	return total
}

type hostItem struct {
	index int
	host  host
}

func (item hostItem) FilterValue() string { return item.host.machineName }

func hostItems(hosts []host) []list.Item {
	items := make([]list.Item, 0, len(hosts))
	for index, current := range hosts {
		items = append(items, hostItem{index: index, host: current})
	}
	for _, current := range hosts {
		for _, website := range current.served {
			items = append(items, serviceItem{target: serviceTarget{current.id, website.route}, machineName: current.machineName, local: current.local, website: website})
		}
	}
	return items
}

type sessionItem struct{ session session }

func (item sessionItem) FilterValue() string {
	return strings.Join([]string{item.session.id, item.session.state, cli.SafeTerminalText(strings.Join(item.session.command, " ")), cli.SafeTerminalText(item.session.cwd)}, " ")
}

func sessionItems(sessions []session) []list.Item {
	items := make([]list.Item, len(sessions))
	for index, current := range sessions {
		items[index] = sessionItem{session: current}
	}
	return items
}

type hostDelegate struct {
	styles   pickerStyles
	privacy  *privacy.Mask
	feedback map[serviceTarget]string
	pending  *cli.PickerServiceActionRequest
}

func (delegate hostDelegate) Height() int  { return 1 }
func (delegate hostDelegate) Spacing() int { return 0 }
func (delegate hostDelegate) Update(tea.Msg, *list.Model) tea.Cmd {
	return nil
}

func (delegate hostDelegate) Render(output io.Writer, browser list.Model, index int, value list.Item) {
	if service, ok := value.(serviceItem); ok {
		delegate.renderService(output, browser, index, service)
		return
	}
	item, ok := value.(hostItem)
	if !ok {
		return
	}
	nameWidth, routeWidth := 0, 0
	for _, entry := range browser.Items() {
		other, ok := entry.(hostItem)
		if !ok {
			continue
		}
		nameWidth = max(nameWidth, ansi.StringWidth(safeText(delegate.privacy.Value("host", other.host.machineName))))
		routeWidth = max(routeWidth, ansi.StringWidth(safeText(delegate.privacy.Value("route", other.host.route))))
	}
	nameWidth = min(nameWidth, 24)
	routeWidth = min(routeWidth, 32)

	selected := index == browser.Index()
	cursor := "  "
	if selected {
		cursor = delegate.styles.cursor.Render("› ")
	}
	glyph := delegate.styles.live.Render("●")
	status := delegate.styles.muted.Render(fmt.Sprintf("%d active  ·  %s", activeSessions(item.host.sessions), count(len(item.host.sessions), "session")))
	if item.host.stale {
		glyph = delegate.styles.warning.Render("▲")
		status = delegate.styles.warning.Render("offline  ·  cached") + delegate.styles.muted.Render("  ·  "+count(len(item.host.sessions), "session"))
	}
	row := cursor + glyph + " " + cell(delegate.styles.item(selected).Render(safeText(delegate.privacy.Value("host", item.host.machineName))), nameWidth)
	if routeWidth > 0 {
		row += "  " + cell(delegate.styles.muted.Render(safeText(delegate.privacy.Value("route", item.host.route))), routeWidth)
	}
	if item.host.nameStale {
		status += delegate.styles.muted.Render("  ·  cached name")
	}
	row += "  " + status
	_, _ = fmt.Fprint(output, truncate(row, browser.Width()))
}

type sessionDelegate struct {
	privacy    *privacy.Mask
	styles     pickerStyles
	now        time.Time
	hostID     string
	inspection inspectionState
	summaries  map[inspectionTarget]sessionLiveSummary
	hostNames  map[string]string
	via        map[string]string
}

func (delegate sessionDelegate) Height() int  { return 1 }
func (delegate sessionDelegate) Spacing() int { return 0 }
func (delegate sessionDelegate) Update(tea.Msg, *list.Model) tea.Cmd {
	return nil
}

// sessionRow is one list line before layout. The terminal title leads when the
// host reports one, because that is what the program itself calls the work;
// the project label then becomes a quieter hint about where it runs.
type sessionRow struct {
	primary    string
	secondary  string
	context    string
	glyphState string
	state      string
	activity   string
	id         string
}

type sessionColumns struct{ state, activity, id int }

const minimumHeadlineColumns = 16

func (delegate sessionDelegate) Render(output io.Writer, browser list.Model, index int, value list.Item) {
	item, ok := value.(sessionItem)
	if !ok {
		return
	}
	delegate.renderRow(output, browser, item.session, index == browser.Index())
}

func (delegate sessionDelegate) renderRow(output io.Writer, browser list.Model, current session, selected bool) {
	row := delegate.row(current, selected)
	columns := delegate.columns(browser)
	width := browser.Width()

	showState, showActivity := true, true
	headline := width - 4 - columns.id - 2 - columns.state - 2 - columns.activity - 2
	if headline < minimumHeadlineColumns {
		showActivity = false
		headline += columns.activity + 2
	}
	if headline < minimumHeadlineColumns {
		showState = false
		headline += columns.state + 2
	}

	cursor := "  "
	if selected {
		cursor = delegate.styles.cursor.Render("› ")
	}
	title := delegate.styles.item(selected).Render(row.primary)
	if row.secondary != "" {
		title += "  " + delegate.styles.muted.Render(row.secondary)
	}
	var line strings.Builder
	line.WriteString(cursor)
	line.WriteString(delegate.styles.stateGlyph(row.glyphState))
	line.WriteString(" ")
	if row.context == "" {
		line.WriteString(cell(title, max(1, headline)))
	} else {
		context := ansi.Truncate(row.context, max(1, headline-10), "…")
		line.WriteString(cell(title, max(1, headline-2-ansi.StringWidth(context))))
		line.WriteString("  " + delegate.styles.muted.Render(context))
	}
	if showState {
		line.WriteString("  " + cell(delegate.styles.stateText(row.state), columns.state))
	}
	if showActivity {
		line.WriteString("  " + cell(delegate.styles.muted.Render(row.activity), columns.activity))
	}
	line.WriteString("  " + delegate.styles.muted.Render(row.id))
	_, _ = fmt.Fprint(output, truncate(line.String(), width))
}

func (delegate sessionDelegate) columns(browser list.Model) sessionColumns {
	var columns sessionColumns
	for index, entry := range browser.Items() {
		item, ok := entry.(sessionItem)
		if !ok {
			continue
		}
		row := delegate.row(item.session, index == browser.Index())
		columns.state = max(columns.state, ansi.StringWidth(row.state))
		columns.activity = max(columns.activity, ansi.StringWidth(row.activity))
		columns.id = max(columns.id, ansi.StringWidth(row.id))
	}
	return columns
}

func (delegate sessionDelegate) row(current session, selected bool) sessionRow {
	row := sessionRow{
		primary:    sessionLabel(current),
		glyphState: current.state,
		state:      sessionStateLabel(current),
		activity:   startedAge(delegate.now, current.createdAt),
		id:         safeText(current.id),
	}
	if current.recovery != nil {
		row.primary, row.secondary = sessionHeadline(sessionLabel(current), current.recovery.Title)
		if endedSession(current) && !current.recovery.CheckpointAt.IsZero() {
			row.activity = "saved " + age(delegate.now, current.recovery.CheckpointAt)
		}
	}
	if current.previousAttempt {
		row.primary = "↳ " + row.primary
		row.context = "previous attempt"
	}
	target := inspectionTarget{hostID: delegate.hostID, sessionID: current.id}
	if summary, ok := delegate.summaries[target]; ok && !endedSession(current) {
		row.primary, row.secondary = sessionHeadline(summarizedSessionLabel(current, summary), summary.terminalTitle)
		row.context = nestedSessionLabel(summary.nested, delegate.hostNames)
		row.activity = rowActivity(delegate.now, summary.observedAt, summary.receivedAt, summary.lastOutputAt, current.createdAt)
	}
	if selected && !endedSession(current) && delegate.inspection.kind == inspectionReady && delegate.inspection.target == target {
		value := delegate.inspection.value
		row.primary, row.secondary = sessionHeadline(inspectedSessionLabel(current, value), value.TerminalTitle)
		row.context = nestedSessionLabel(value.Nested, delegate.hostNames)
		if !delegate.inspection.beforePicker {
			row.glyphState, row.state = "detached", "detached"
			if value.Attached {
				row.glyphState, row.state = "running", "in use"
			}
		}
		row.activity = rowActivity(delegate.now, value.ObservedAt, delegate.inspection.receivedAt, value.LastOutputAt, current.createdAt)
	}
	row.context = appendRowLabel(row.context, delegate.via[current.id])
	return delegate.privacyRow(row)
}

func sessionHeadline(label, title string) (primary, secondary string) {
	title = strings.TrimSpace(safeText(title))
	if title == "" || title == label {
		return label, ""
	}
	return title, label
}

func startedAge(now, createdAt time.Time) string {
	return "started " + age(now, createdAt) + " ago"
}

// rowActivity prefers the last output the host observed, shifted by the time
// since that observation arrived. A session that has not printed yet falls
// back to its age so the column never reads as an error.
func rowActivity(now, observedAt, receivedAt time.Time, lastOutputAt *time.Time, createdAt time.Time) string {
	if lastOutputAt == nil {
		return startedAge(now, createdAt)
	}
	if observedAt.IsZero() {
		observedAt = now
	}
	if !receivedAt.IsZero() && now.After(receivedAt) {
		observedAt = observedAt.Add(now.Sub(receivedAt))
	}
	return outputAge(observedAt, lastOutputAt)
}

// sessionStateLabel names a hibernated session for what it is. On the wire it
// stays exited, which is also what keeps Enter on the conversation resume.
func sessionStateLabel(current session) string {
	if current.hibernation != nil {
		return "hibernated · " + safeText(string(current.hibernation.Provider))
	}
	if current.uncertain {
		return unknownValue
	}
	return catalogSessionState(current.state)
}

func catalogSessionState(state string) string {
	if state == "running" {
		return "in use"
	}
	return safeText(state)
}

func sessionLabel(current session) string {
	process := ""
	if len(current.command) > 0 {
		process = current.command[0]
	}
	directory := current.cwd
	if current.recovery != nil && current.recovery.ShellDirectory != "" {
		directory = current.recovery.ShellDirectory
	}
	if current.recovery != nil && current.recovery.Agent != nil && current.recovery.Remote == nil && endedSession(current) {
		process = string(current.recovery.Agent.Provider)
		directory = current.recovery.Agent.Directory
	}
	return sessionLabelParts(directory, process)
}

func inspectedSessionLabel(current session, inspection cli.SessionInspection) string {
	return summarizedSessionLabel(current, sessionLiveSummary{
		currentDirectory:  inspection.CurrentDirectory,
		foregroundCommand: inspection.ForegroundCommand,
	})
}

func summarizedSessionLabel(current session, summary sessionLiveSummary) string {
	directory := summary.currentDirectory
	if directory == "" {
		directory = current.cwd
	}
	process := firstCommandWord(summary.foregroundCommand)
	if process == "" && len(current.command) > 0 {
		process = current.command[0]
	}
	return sessionLabelParts(directory, process)
}

func sessionLabelParts(directory, process string) string {
	project := ""
	if cwd := strings.TrimRight(safeText(directory), "/"); cwd != "" {
		project = path.Base(cwd)
		if project == "." || project == "/" {
			project = ""
		}
	}
	if process = safeText(process); process != "" {
		process = path.Base(process)
		if process == "." || process == "/" {
			process = ""
		}
	}
	switch {
	case project != "" && process != "":
		return project + " · " + process
	case project != "":
		return project
	case process != "":
		return process
	default:
		return "untitled session"
	}
}

func firstCommandWord(command string) string {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func safeText(value string) string { return cli.SafeTerminalText(value) }

func age(now, created time.Time) string {
	duration := now.Sub(created).Round(time.Second)
	if duration < 0 {
		duration = 0
	}
	switch {
	case duration < time.Minute:
		return fmt.Sprintf("%ds", int(duration.Seconds()))
	case duration < time.Hour:
		return fmt.Sprintf("%dm", int(duration.Minutes()))
	case duration < 24*time.Hour:
		return fmt.Sprintf("%dh", int(duration.Hours()))
	default:
		return fmt.Sprintf("%dd", int(duration.Hours()/24))
	}
}

type pickerStyles struct {
	title   lipgloss.Style
	cursor  lipgloss.Style
	accent  lipgloss.Style
	warning lipgloss.Style
	muted   lipgloss.Style
	command lipgloss.Style
	key     lipgloss.Style
	live    lipgloss.Style
	border  lipgloss.Style
}

func newPickerStyles() pickerStyles {
	return pickerStyles{
		title:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#C4A7FF")),
		cursor:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#9D7CFF")),
		accent:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#E8DEFF")),
		warning: lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFB86C")),
		muted:   lipgloss.NewStyle().Faint(true),
		command: lipgloss.NewStyle().Foreground(lipgloss.Color("#D8DEE9")),
		key:     lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#C4A7FF")),
		live:    lipgloss.NewStyle().Foreground(lipgloss.Color("#A6E3A1")),
		border:  lipgloss.NewStyle().Faint(true),
	}
}

func (styles pickerStyles) item(selected bool) lipgloss.Style {
	if selected {
		return styles.accent
	}
	return lipgloss.NewStyle()
}

// stateGlyph varies shape as well as color so the column still reads on a
// monochrome terminal: filled for in use, hollow for waiting, a point for done.
func (styles pickerStyles) stateGlyph(state string) string {
	switch state {
	case "running":
		return styles.live.Render("●")
	case "detached":
		return styles.cursor.Render("○")
	case "interrupted":
		return styles.warning.Render("▲")
	default:
		return styles.muted.Render("·")
	}
}

func (styles pickerStyles) stateText(state string) string {
	if state == "interrupted" {
		return styles.warning.Render(state)
	}
	return styles.muted.Render(state)
}

const forgetLabel = "forget"

// unknownValue is what the picker shows for something it cannot tell.
const unknownValue = "unknown"

// hint is one footer entry. An empty key renders a plain status phrase.
type hint struct{ key, label string }

func (styles pickerStyles) hints(hints ...hint) string {
	parts := make([]string, 0, len(hints))
	for _, current := range hints {
		switch {
		case current.key == "":
			parts = append(parts, styles.muted.Render(current.label))
		case current.label == "":
			parts = append(parts, styles.key.Render(current.key))
		default:
			parts = append(parts, styles.key.Render(current.key)+" "+styles.muted.Render(current.label))
		}
	}
	return strings.Join(parts, "  ")
}

// currentSession is the highlighted session and the host showing it.
func (m *model) currentSession() (host, session, bool) {
	current := m.currentHost()
	item, ok := m.list.SelectedItem().(sessionItem)
	if !ok {
		return current, session{}, false
	}
	return current, item.session, true
}
