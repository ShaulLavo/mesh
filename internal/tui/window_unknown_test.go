package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/protocol"
)

func TestWindowPromptNeverPreselectsAnUnknownSession(t *testing.T) {
	usable := protocol.SessionInfo{ID: "7K3D", State: "detached", CreatedAt: pickerTestNow}
	unknown := protocol.SessionInfo{ID: "91AZ", State: "detached", CreatedAt: pickerTestNow.Add(time.Minute), UnknownReason: "its worker is gone"}
	for name, test := range map[string]struct {
		rows []protocol.SessionInfo
		want cli.WindowSelection
	}{
		"beside a usable shell": {rows: []protocol.SessionInfo{unknown, usable}, want: cli.WindowSelection{SessionID: "7K3D"}},
		"alone":                 {rows: []protocol.SessionInfo{unknown}, want: cli.WindowSelection{New: true}},
	} {
		t.Run(name, func(t *testing.T) {
			current := newWindowModel(context.Background(), cli.WindowInput{MachineName: "laptop", HostID: "laptop-id", Sessions: test.rows}, pickerTestNow.Add(time.Hour))
			assertWindowSelection(t, current, key(tea.KeyEnter), test.want)
			chosen := assertWindowSelection(t, current, runeKey('1'), cli.WindowSelection{SessionID: "91AZ", FullPicker: true})
			if view := ansi.Strip(chosen.View().Content); !strings.Contains(view, "unknown") || !strings.Contains(view, "enter open picker") {
				t.Fatalf("unknown row view:\n%s", view)
			}
		})
	}
}

func assertWindowSelection(t *testing.T, current windowModel, press tea.KeyPressMsg, want cli.WindowSelection) windowModel {
	t.Helper()
	updated, _ := current.Update(press)
	chosen := updated.(windowModel)
	if chosen.selection == nil || *chosen.selection != want {
		t.Fatalf("selection = %#v, want %#v", chosen.selection, want)
	}
	return chosen
}
