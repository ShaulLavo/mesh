package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/worker"
)

// The picker offered a plain attach from a cached row. What the session needs now
// is a choice for the live row, so the picker opens on it again.
func TestPickerAsksAgainWhenAPlainAttachIsNoLongerEnough(t *testing.T) {
	const hostID, sessionID = "khI9qfAZ1eqQXe4C2JhMIfS8lwSL_GC5Aef-MsKEYZE", "7K3D"
	plain := PickerSelection{HostID: hostID, SessionID: sessionID}
	for _, test := range []struct {
		name   string
		state  string
		choice PickerSelection
		want   string
		calls  int
		notice string
	}{
		{name: "detached", state: worker.StateDetached, want: protocol.TypeAttachDetached, calls: 1},
		{name: "attached, then nothing", state: worker.StateRunning, calls: 2, notice: "Did not attach: 7K3D is in use"},
		{name: "attached, then takeover", state: worker.StateRunning, choice: PickerSelection{HostID: hostID, SessionID: sessionID, TakeOver: true}, want: protocol.TypeAttach, calls: 2, notice: "Did not attach: 7K3D is in use"},
		{name: "interrupted, then nothing", state: worker.StateInterrupted, calls: 2, notice: "Did not attach: 7K3D is interrupted"},
		{name: "exited, then nothing", state: worker.StateExited, calls: 2, notice: "Did not attach: 7K3D has ended"},
		{name: "interrupted, then recovery", state: worker.StateInterrupted, choice: PickerSelection{HostID: hostID, SessionID: sessionID, Relaunch: true}, want: protocol.TypeRecover, calls: 2, notice: "Did not attach: 7K3D is interrupted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := setupCommandTestHost(t)
			host.sessionState, host.recoverTo = test.state, "91AZ"
			host.attachError = func(id string) (string, string) {
				if id != sessionID || test.state != worker.StateRunning || host.attached().Type != protocol.TypeAttachDetached {
					return "", ""
				}
				return protocol.ReasonAttached, "session is already attached"
			}
			calls := 0
			_, _, err := executeCommand(t, Dependencies{DialHost: host.dial, DialControl: host.dial, Picker: func(_ context.Context, input PickerInput) (PickerSelection, error) {
				calls++
				if calls == 1 {
					return plain, nil
				}
				if input.OpenHostID != hostID || input.OpenSessionID != sessionID {
					t.Errorf("picker opened on %q %q, want the same session", input.OpenHostID, input.OpenSessionID)
				}
				if input.Notice != test.notice {
					t.Errorf("notice = %q, want %q", input.Notice, test.notice)
				}
				if host.eventCount(protocol.TypeAttach)+host.eventCount(protocol.TypeRecover) != 0 {
					t.Errorf("took over or recovered before the choice: %v", host.recorded())
				}
				return test.choice, nil
			}}, "--raw")
			if err != nil || calls != test.calls {
				t.Fatalf("picker calls = %d, want %d, error %v", calls, test.calls, err)
			}
			if test.want != "" && host.eventCount(test.want) != 1 {
				t.Fatalf("events = %v, want one %s", host.recorded(), test.want)
			}
			if test.want == "" && host.eventCount(protocol.TypeAttach)+host.eventCount(protocol.TypeRecover) != 0 {
				t.Fatalf("events = %v after no choice", host.recorded())
			}
		})
	}
}

func TestPickerAsksAgainForALocalSessionThatEnded(t *testing.T) {
	setupLocalCommandTest(t)
	writeLocalSessionDir(t, "70C7", worker.StateExited)
	var opened []PickerInput
	_, _, err := executeCommand(t, Dependencies{Picker: func(_ context.Context, input PickerInput) (PickerSelection, error) {
		opened = append(opened, input)
		if len(opened) > 1 {
			return PickerSelection{}, nil
		}
		return PickerSelection{HostID: localHostID(), SessionID: "70C7"}, nil
	}}, "--raw")
	if err != nil || len(opened) != 2 {
		t.Fatalf("picker calls = %d, want 2, error %v", len(opened), err)
	}
	again := opened[1]
	if again.OpenHostID != localHostID() || again.OpenSessionID != "70C7" || again.Notice != "Did not attach: 70C7 has ended" {
		t.Fatalf("picker opened on %q %q with notice %q", again.OpenHostID, again.OpenSessionID, again.Notice)
	}
}

// A host that stopped answering cannot say what the session needs.
func TestPickerReportsAFailedLookupForACachedEndedSession(t *testing.T) {
	host := setupCommandTestHost(t)
	host.sessionState = worker.StateInterrupted
	cache, err := OpenCatalogCache(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Save(t.Context(), host.host, []protocol.SessionInfo{{
		ID: "7K3D", HostID: host.host.ID, Command: []string{"bash"}, Cwd: "/work", State: worker.StateInterrupted, CreatedAt: commandTestTime,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	offline := func(context.Context, HostRecord) (transport.Conn, error) { return nil, errors.New("host is offline") }
	calls := 0
	_, _, err = executeCommand(t, Dependencies{DialHost: offline, DialControl: offline, Picker: func(context.Context, PickerInput) (PickerSelection, error) {
		calls++
		return PickerSelection{HostID: host.host.ID, SessionID: "7K3D"}, nil
	}}, "--raw")
	if err == nil || !strings.Contains(err.Error(), "host is offline") || calls != 1 {
		t.Fatalf("picker calls = %d, error = %v", calls, err)
	}
}
