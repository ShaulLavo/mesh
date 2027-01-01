package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"

	"github.com/shaul/mesh/internal/cli"
)

// ErrNonInteractive tells callers that bare mesh needs a real terminal.
var ErrNonInteractive = errors.New("interactive picker needs a terminal; run mesh <host> or mesh <session-id>")

// NewCLIPicker adapts the terminal picker to the selection-only CLI boundary.
func NewCLIPicker(input, output *os.File) cli.PickerFunc {
	return func(ctx context.Context, catalog cli.PickerInput) (cli.PickerSelection, error) {
		if input == nil || output == nil || !term.IsTerminal(input.Fd()) || !term.IsTerminal(output.Fd()) {
			return cli.PickerSelection{}, ErrNonInteractive
		}
		pickerContext, cancel := context.WithCancel(ctx)
		defer cancel()
		final, err := runProgram(pickerContext, newPickerModel(pickerContext, catalog, time.Now()), input, output)
		if err != nil {
			return cli.PickerSelection{}, fmt.Errorf("interactive picker: %w", err)
		}
		finished, ok := final.(model)
		if !ok {
			return cli.PickerSelection{}, fmt.Errorf("interactive picker returned model %T", final)
		}
		if finished.selection == nil {
			finished.selection = cancelSelection{}
		}
		return cliSelection(finished.selection), nil
	}
}

func newPickerModel(ctx context.Context, catalog cli.PickerInput, now time.Time) model {
	current := newInspectingModel(ctx, hostCatalog(catalog), catalog.Inspect, now)
	current.privacy = catalog.Privacy
	current.refreshMainDelegate()
	current.refresh = catalog.Refresh
	current.act = catalog.Action
	current.watchServices = catalog.WatchServices
	current.serviceAct = catalog.ServiceAction
	current.loadHosts = catalog.LoadHosts
	for _, containing := range catalog.ContainingSessions {
		current.containingPath = append(current.containingPath, containing.Identity)
		state := containingSessionState{receivedAt: containing.ReceivedAt}
		if containing.Snapshot != nil {
			value := cloneSessionInspection(*containing.Snapshot)
			state.snapshot = &value
			if state.receivedAt.IsZero() {
				state.receivedAt = now
			}
		}
		current.containingSessions[containingSessionKey{
			hostID: containing.Identity.HostID, sessionID: containing.Identity.SessionID,
		}] = state
	}
	current.rememberContainingSessionSnapshots()
	if catalog.OpenHostID != "" {
		current.openHostSessions(catalog.OpenHostID)
	}
	if current.screen == sessionScreen && catalog.OpenSessionID != "" {
		current.openSession(catalog.OpenSessionID)
	}
	current.notice, current.openNotice = catalog.Notice, catalog.Notice
	return current
}

func (m *model) openSession(id string) {
	index, found := sessionIndex(m.currentHost().sessions, id)
	if !found {
		m.showHosts()
		return
	}
	m.list.Select(index)
}

func (m *model) rememberContainingSessionSnapshots() {
	for _, current := range m.hosts {
		for key, containing := range m.containingSessions {
			if current.id != key.hostID || containing.snapshot == nil {
				continue
			}
			m.rememberSessionSummary(
				inspectionTarget{hostID: current.id, sessionID: key.sessionID},
				*containing.snapshot,
			)
		}
	}
}

func runProgram(ctx context.Context, initial tea.Model, input io.Reader, output io.Writer) (tea.Model, error) {
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	program := tea.NewProgram(
		initial,
		tea.WithContext(run),
		tea.WithInput(input),
		tea.WithOutput(output),
		tea.WithoutSignals(),
	)
	var readers sync.WaitGroup
	if picker, ok := initial.(model); ok && picker.watchServices != nil {
		readers.Go(func() {
			err := picker.watchServices(run, func(update cli.PickerServicesUpdate) { program.Send(pickerServicesMsg(update)) })
			if err != nil && run.Err() == nil {
				program.Send(pickerServicesFailedMsg{err})
			}
		})
	}
	final, err := program.Run()
	cancel()
	readers.Wait()
	return final, err
}

func hostCatalog(input cli.PickerInput) []host {
	hosts := make([]host, len(input.Hosts))
	for index, catalog := range input.Hosts {
		sessions := make([]session, len(catalog.Sessions))
		for sessionIndex, current := range catalog.Sessions {
			sessions[sessionIndex] = session{
				id:           current.ID,
				state:        current.State,
				command:      append([]string(nil), current.Command...),
				cwd:          current.Cwd,
				createdAt:    current.CreatedAt,
				lastActiveAt: current.LastActiveAt(),
				recovery:     cloneRecovery(current.Recovery), recoveryError: current.RecoveryError, agentStatus: current.AgentStatus,
				replacementID: current.ReplacementID, recoveredFrom: current.RecoveredFrom,
				recoveryDetailsOmitted: current.RecoveryDetailsOmitted,
				recoveryPending:        current.RecoveryPending,
				uncertain:              current.UnknownReason != "",
			}
			if marker := cli.Hibernation(current); marker != nil {
				copied := *marker
				sessions[sessionIndex].hibernation = &copied
			}
		}
		route := catalog.Host.TailscaleName
		if route == "" {
			route = endpointRoute(catalog.Host.Endpoint)
		}
		if catalog.Local {
			route = "this host"
		}
		hosts[index] = host{record: catalog.Host, id: catalog.Host.ID, machineName: cli.HostLabel(catalog.Host), route: route, nameStale: catalog.Host.MachineName != "" && (!catalog.Host.NameVerified || catalog.Stale), stale: catalog.Stale, local: catalog.Local, sessions: orderSessionsByActivity(sessions)}
	}
	projectPickerNames(hosts)
	sort.SliceStable(hosts, func(i, j int) bool { return hosts[i].local && !hosts[j].local })
	return hosts
}

func orderSessionsByActivity(sessions []session) []session {
	ordered := groupRecoveryAttempts(sessions)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].lastActiveAt.After(ordered[j].lastActiveAt)
	})
	return ordered
}

func endpointRoute(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return endpoint
}

func cliSelection(selected selection) cli.PickerSelection {
	switch selected := selected.(type) {
	case cancelSelection:
		return cli.PickerSelection{}
	case attachSelection:
		return cli.PickerSelection{HostID: selected.hostID, SessionID: selected.sessionID, Relaunch: selected.relaunch, TakeOver: selected.takeOver, RecoveryAction: selected.recoveryAction}
	case newSelection:
		return cli.PickerSelection{HostID: selected.hostID, Local: selected.local, New: true}
	case resumeSelection:
		return cli.PickerSelection{HostID: selected.hostID}
	case wakeSelection:
		return cli.PickerSelection{HostID: selected.hostID, Wake: true}
	default:
		panic(fmt.Sprintf("tui: unknown picker selection %T", selected))
	}
}

func projectPickerNames(hosts []host) {
	records := make([]cli.HostRecord, 0, len(hosts))
	for _, host := range hosts {
		if host.record.ID != "" {
			records = append(records, host.record)
		}
	}
	cli.ProjectHostNames(records)
	byID := make(map[string]cli.HostRecord, len(records))
	for _, record := range records {
		byID[record.ID] = record
	}
	for index := range hosts {
		if record, ok := byID[hosts[index].id]; ok {
			hosts[index].record = record
			hosts[index].machineName = cli.HostLabel(record)
		}
	}
}
