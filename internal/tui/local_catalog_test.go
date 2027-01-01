package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/protocol"
)

func TestPickerRendersLocalBeforeLoadingRemoteHosts(t *testing.T) {
	calls := 0
	input := cli.PickerInput{
		Hosts: []cli.HostSessions{
			{Host: cli.HostRecord{ID: "pc-id", MachineName: "pc"}, Stale: true},
			{Host: cli.HostRecord{ID: "laptop-id", MachineName: "laptop"}, Local: true, Sessions: []protocol.SessionInfo{{ID: "7K3D", State: "detached"}}},
		},
		LoadHosts: func(context.Context) ([]cli.HostSessions, error) {
			calls++
			return []cli.HostSessions{
				{Host: cli.HostRecord{ID: "laptop-id", MachineName: "laptop"}, Local: true, Sessions: []protocol.SessionInfo{{ID: "WRONG", State: "running"}}},
				{Host: cli.HostRecord{ID: "pc-id", MachineName: "pc"}, Sessions: []protocol.SessionInfo{{ID: "91AZ", State: "running"}}},
			}, nil
		},
	}
	current := newPickerModel(context.Background(), input, pickerTestNow)
	view := ansi.Strip(current.View().Content)
	if calls != 0 || !strings.Contains(view, "this host") || strings.Index(view, "laptop") > strings.Index(view, "pc") {
		t.Fatalf("local first render calls %d:\n%s", calls, view)
	}
	command := current.Init()
	if command == nil || calls != 0 {
		t.Fatalf("Init called loader synchronously: %d calls", calls)
	}
	updated, _ := current.Update(command())
	current = updated.(model)
	if calls != 1 || current.hosts[0].sessions[0].id != "7K3D" || current.hosts[1].sessions[0].id != "91AZ" || current.hosts[1].stale {
		t.Fatalf("loaded hosts = %#v; calls %d", current.hosts, calls)
	}
	assertFits(t, current.View().Content, 80, 24)
}

func TestDelayedCatalogPreservesOpenHostAndCurrentSelection(t *testing.T) {
	current := newPickerModel(context.Background(), cli.PickerInput{
		Hosts: []cli.HostSessions{
			{Host: cli.HostRecord{ID: "laptop-id", MachineName: "laptop"}, Local: true},
			{Host: cli.HostRecord{ID: "pc-id", MachineName: "pc"}, Sessions: []protocol.SessionInfo{{ID: "91AZ", State: "detached"}}},
		},
		OpenHostID: "pc-id",
	}, pickerTestNow)
	updated, _ := current.Update(hostCatalogLoadedMsg{hosts: []cli.HostSessions{
		{Host: cli.HostRecord{ID: "pc-id", MachineName: "pc"}, Sessions: []protocol.SessionInfo{{ID: "7K3D", State: "detached"}}},
		{Host: cli.HostRecord{ID: "pi-id", MachineName: "pi"}},
	}})
	current = updated.(model)
	if current.screen != sessionScreen || current.currentHost().machineName != "pc" || current.selectedSessionID() != "91AZ" || len(current.hosts) != 3 {
		t.Fatalf("delayed catalog moved selection: host %q, session %q, hosts %d", current.currentHost().machineName, current.selectedSessionID(), len(current.hosts))
	}
}

func TestPickerRelaunchAndExplicitTakeoverSelection(t *testing.T) {
	for _, test := range []struct {
		state    string
		relaunch bool
		takeOver bool
		footer   string
	}{
		{state: "interrupted", relaunch: true, footer: "enter Open shell"},
		{state: "running", takeOver: true, footer: "enter take over"},
		{state: "detached", footer: "enter attach"},
	} {
		t.Run(test.state, func(t *testing.T) {
			current := newPickerModel(context.Background(), cli.PickerInput{
				Hosts:      []cli.HostSessions{{Host: cli.HostRecord{ID: "laptop", MachineName: "laptop"}, Local: true, Sessions: []protocol.SessionInfo{{ID: "7K3D", State: test.state}}}},
				OpenHostID: "laptop",
			}, pickerTestNow)
			view := ansi.Strip(current.View().Content)
			if !strings.Contains(view, test.footer) {
				t.Fatalf("footer lacks %q:\n%s", test.footer, view)
			}
			current = updateModel(t, current, key(tea.KeyEnter))
			selected := cliSelection(current.selection)
			if selected.Relaunch != test.relaunch || selected.TakeOver != test.takeOver || selected.SessionID != "7K3D" {
				t.Fatalf("selection = %#v", selected)
			}
			assertFits(t, view, 80, 24)
		})
	}
}

// Enter on a cached row must not carry a takeover or recovery to the live session.
func TestPickerTakesOverAndRecoversOnlyFromALiveRow(t *testing.T) {
	for _, state := range []string{"running", "detached", "interrupted", "exited"} {
		t.Run(state, func(t *testing.T) {
			remote := cli.HostSessions{
				Host: cli.HostRecord{ID: "pc-id", MachineName: "pc"}, Stale: true,
				Sessions: []protocol.SessionInfo{{ID: "7K3D", HostID: "pc-id", State: state}},
			}
			current := newPickerModel(t.Context(), cli.PickerInput{Hosts: []cli.HostSessions{remote}, OpenHostID: "pc-id"}, pickerTestNow)
			if view := ansi.Strip(current.View().Content); !strings.Contains(view, "enter try attach") {
				t.Fatalf("cached footer =\n%s", view)
			}
			want := cli.PickerSelection{HostID: "pc-id", SessionID: "7K3D"}
			if got := cliSelection(updateModel(t, current, key(tea.KeyEnter)).selection); got != want {
				t.Errorf("cached selection = %+v, want %+v", got, want)
			}

			remote.Stale = false
			current = updateModel(t, current, catalogRefreshResultMsg{epoch: current.catalogEpoch, hostID: "pc-id", snapshot: cli.PickerHostSnapshot{Sessions: remote}})
			want.TakeOver, want.Relaunch = state == "running", state == "interrupted" || state == "exited"
			if got := cliSelection(updateModel(t, current, key(tea.KeyEnter)).selection); got != want {
				t.Errorf("live selection = %+v, want %+v", got, want)
			}
		})
	}
}

// Rows read for an earlier visit are cached until this visit's refresh succeeds.
func TestPickerTreatsARevisitedHostAsCachedUntilItRefreshes(t *testing.T) {
	for _, local := range []bool{false, true} {
		for _, state := range []string{"running", "interrupted"} {
			t.Run(fmt.Sprintf("local=%t %s", local, state), func(t *testing.T) {
				live := cli.HostSessions{
					Host: cli.HostRecord{ID: "pc-id", MachineName: "pc", NameVerified: true}, Local: local,
					Sessions: []protocol.SessionInfo{{ID: "7K3D", HostID: "pc-id", State: state}},
				}
				current := newPickerModel(t.Context(), cli.PickerInput{
					Hosts: []cli.HostSessions{live},
					Refresh: func(context.Context, string) (cli.PickerHostSnapshot, error) {
						return cli.PickerHostSnapshot{Sessions: live}, nil
					},
				}, pickerTestNow)
				refreshed := func(m model, err error) model {
					return updateModel(t, m, catalogRefreshResultMsg{epoch: m.catalogEpoch, hostID: "pc-id", snapshot: cli.PickerHostSnapshot{Sessions: live}, err: err})
				}
				plain := cli.PickerSelection{HostID: "pc-id", SessionID: "7K3D"}
				full := plain
				full.TakeOver, full.Relaunch = state == "running", state == "interrupted"

				for visit := range 2 {
					current = updateModel(t, current, key(tea.KeyEnter))
					for _, attempt := range []model{current, refreshed(current, errors.New("no answer"))} {
						view := ansi.Strip(attempt.View().Content)
						if !strings.Contains(view, "enter try attach") || !strings.Contains(view, "refreshing…  ·  cached") || strings.Contains(view, "offline") {
							t.Fatalf("visit %d before the refresh =\n%s", visit, view)
						}
						if got := cliSelection(updateModel(t, attempt, key(tea.KeyEnter)).selection); got != plain {
							t.Errorf("visit %d cached selection = %+v, want %+v", visit, got, plain)
						}
						if refused := updateModel(t, attempt, runeKey('c')); refused.selection != nil {
							t.Errorf("visit %d restarted from a cached row: %+v", visit, refused.selection)
						}
					}
					current = refreshed(current, nil)
					if got := cliSelection(updateModel(t, current, key(tea.KeyEnter)).selection); got != full {
						t.Errorf("visit %d live selection = %+v, want %+v", visit, got, full)
					}
					current = updateModel(t, current, key(tea.KeyEscape))
					if view := ansi.Strip(current.View().Content); strings.Contains(view, "offline") || strings.Contains(view, "cached") {
						t.Fatalf("host list after visit %d =\n%s", visit, view)
					}
				}
			})
		}
	}
}

func TestPickerSaysWhyItOpenedAgain(t *testing.T) {
	const notice = "Did not attach: 7K3D is in use"
	remote := cli.HostSessions{
		Host: cli.HostRecord{ID: "pc-id", MachineName: "pc"}, Stale: true,
		Sessions: []protocol.SessionInfo{{ID: "7K3D", HostID: "pc-id", State: "running"}},
	}
	open := func(session string) model {
		return newPickerModel(t.Context(), cli.PickerInput{Hosts: []cli.HostSessions{remote}, OpenHostID: "pc-id", OpenSessionID: session, Notice: notice}, pickerTestNow)
	}
	expect := func(m model, want bool) {
		t.Helper()
		if view := ansi.Strip(m.View().Content); strings.Contains(view, notice) != want {
			t.Fatalf("notice shown = %t, want %t:\n%s", !want, want, view)
		}
	}
	expect(open("GONE"), true)
	current := open("7K3D")
	expect(current, true)
	refresh := func(stale bool, state string) {
		next := remote
		next.Stale, next.Sessions = stale, []protocol.SessionInfo{{ID: "7K3D", HostID: "pc-id", State: state}}
		current = updateModel(t, current, catalogRefreshResultMsg{epoch: current.catalogEpoch, hostID: "pc-id", snapshot: cli.PickerHostSnapshot{Sessions: next}})
	}
	refresh(true, "running")
	expect(current, true)
	refresh(false, "running")
	expect(current, true)
	refresh(false, "running")
	expect(current, true)
	refresh(false, "detached")
	expect(current, false)
}

func TestPickerKeepsTheOpenNoticeOnItsOwnRow(t *testing.T) {
	const notice = "Did not attach: 7K3D is in use"
	hosts := []cli.HostSessions{
		{Host: cli.HostRecord{ID: "pc-id", MachineName: "pc"}, Stale: true, Sessions: []protocol.SessionInfo{
			{ID: "7K3D", HostID: "pc-id", State: "running"}, {ID: "91AZ", HostID: "pc-id", State: "running"},
		}},
		{Host: cli.HostRecord{ID: "mac-id", MachineName: "mac"}, Stale: true, Sessions: []protocol.SessionInfo{{ID: "5XQT", HostID: "mac-id", State: "running"}}},
	}
	for _, test := range []struct {
		name, session string
		keys          []rune
	}{
		{"another row", "7K3D", []rune{tea.KeyDown}},
		{"another host", "7K3D", []rune{tea.KeyEscape, tea.KeyDown, tea.KeyEnter}},
		{"a host opened from the list", "GONE", []rune{tea.KeyEnter}},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := newPickerModel(t.Context(), cli.PickerInput{Hosts: hosts, OpenHostID: "pc-id", OpenSessionID: test.session, Notice: notice}, pickerTestNow)
			for _, pressed := range test.keys {
				current = updateModel(t, current, key(pressed))
			}
			if current.screen != sessionScreen {
				t.Fatalf("screen = %v, want the session screen", current.screen)
			}
			next := hosts[current.selectedHost]
			next.Stale = false
			next.Sessions = []protocol.SessionInfo{next.Sessions[0]}
			next.Sessions[0].State = "detached"
			current = updateModel(t, current, catalogRefreshResultMsg{epoch: current.catalogEpoch, hostID: next.Host.ID, snapshot: cli.PickerHostSnapshot{Sessions: next}})
			if view := ansi.Strip(current.View().Content); strings.Contains(view, notice) {
				t.Fatalf("the notice came back:\n%s", view)
			}
		})
	}
}

func TestNestedSessionLabelsResolveHostAndContainingSession(t *testing.T) {
	local := protocol.SessionIdentity{HostID: "laptop-id", SessionID: "7K3D"}
	remote := protocol.SessionIdentity{HostID: "pc-id", SessionID: "91AZ"}
	current := newPickerModel(context.Background(), cli.PickerInput{
		Hosts: []cli.HostSessions{
			{Host: cli.HostRecord{ID: local.HostID, MachineName: "laptop"}, Local: true, Sessions: []protocol.SessionInfo{{ID: local.SessionID, State: "running"}}},
			{Host: cli.HostRecord{ID: remote.HostID, MachineName: "pc"}, Sessions: []protocol.SessionInfo{{ID: remote.SessionID, State: "running"}}},
		},
		ContainingSessions: []cli.PickerContainingSession{
			{Identity: remote},
			{Identity: local, Snapshot: &cli.SessionInspection{Nested: []protocol.SessionIdentity{remote}}},
		},
		OpenHostID: local.HostID,
	}, pickerTestNow)
	current.refreshSessionDelegate()
	if view := ansi.Strip(current.View().Content); !strings.Contains(view, "on pc/91AZ") {
		t.Fatalf("local nested label missing:\n%s", view)
	}
	current.openHostSessions(remote.HostID)
	current.refreshSessionDelegate()
	if view := ansi.Strip(current.View().Content); !strings.Contains(view, "via 7K3D") || !strings.Contains(view, "enter take over") {
		t.Fatalf("remote containment label missing:\n%s", view)
	}
}

func TestNestedLabelsEscapeHostNames(t *testing.T) {
	label := nestedSessionLabel([]protocol.SessionIdentity{{HostID: "pc-id", SessionID: "91AZ"}}, map[string]string{"pc-id": "pc\x1b[2J\n"})
	if strings.ContainsAny(label, "\x1b\n") {
		t.Fatalf("unsafe nesting label = %q", label)
	}
}
