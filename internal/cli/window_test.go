package cli

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/transport"
	"github.com/shaul/mesh/internal/worker"
)

func TestWindowFlagsRejectInvalidEntryBeforeDiscovery(t *testing.T) {
	setupCommandTestHost(t)
	for _, args := range [][]string{
		{"--window"}, {"--take"}, {"--window", "pc"}, {"--window", "--resume"}, {"--window", "--", "bash"},
	} {
		_, _, err := executeCommand(t, Dependencies{DialHost: func(context.Context, HostRecord) (transport.Conn, error) {
			t.Fatal("invalid window command queried the network")
			return nil, errors.New("unexpected dial")
		},
			DialControl: func(context.Context, HostRecord) (transport.Conn, error) {
				t.Fatal("invalid window command queried the network")
				return nil, errors.New("unexpected dial")
			},
		}, args...)
		if err == nil {
			t.Fatalf("%v succeeded", args)
		}
	}
	rows, err := List()
	if err != nil || len(rows) != 0 {
		t.Fatalf("invalid window command created sessions: %#v, %v", rows, err)
	}
}

func TestPickerStartsWithLocalCatalogBeforeRemoteDiscovery(t *testing.T) {
	host := setupCommandTestHost(t)
	called := false
	_, _, err := executeCommand(t, Dependencies{
		DialHost: host.dial, DialControl: host.dial,
		Picker: func(ctx context.Context, input PickerInput) (PickerSelection, error) {
			called = true
			if len(host.recorded()) != 0 || len(input.Hosts) != 2 || !input.Hosts[0].Local || input.Hosts[0].Host.MachineName != localHostID() {
				t.Fatalf("picker did not receive local catalog before network: %#v, events %v", input.Hosts, host.recorded())
			}
			local, err := input.Refresh(ctx, localHostID())
			if err != nil || !local.Sessions.Local || len(host.recorded()) != 0 {
				t.Fatalf("local refresh used remote discovery: %#v, %v", local, err)
			}
			loaded, err := input.LoadHosts(ctx)
			if err != nil || len(loaded) != 1 || loaded[0].Host.MachineName != "pc" || loaded[0].Stale {
				t.Fatalf("async catalog = %#v, %v", loaded, err)
			}
			return PickerSelection{}, nil
		},
	})
	if err != nil || !called {
		t.Fatalf("picker result = %v, called %t", err, called)
	}
}

func TestPickerResumeNeverTakesAnAttachedSession(t *testing.T) {
	for _, state := range []string{worker.StateRunning, worker.StateDetached} {
		t.Run(state, func(t *testing.T) {
			host := setupCommandTestHost(t)
			host.sessionState = state
			_, _, err := executeCommand(t, Dependencies{DialHost: host.dial, DialControl: host.dial, Picker: func(context.Context, PickerInput) (PickerSelection, error) {
				return PickerSelection{HostID: "khI9qfAZ1eqQXe4C2JhMIfS8lwSL_GC5Aef-MsKEYZE"}, nil
			}}, "--raw")
			if state == worker.StateRunning {
				if err == nil || !strings.Contains(err.Error(), "no detached sessions") {
					t.Fatalf("resume in-use session = %v", err)
				}
				if host.eventCount(protocol.TypeAttach)+host.eventCount(protocol.TypeAttachDetached) != 0 {
					t.Fatal("resume attached a session already in use")
				}
			} else if err != nil || host.attached().Type != protocol.TypeAttachDetached {
				t.Fatalf("detached resume = %#v, %v", host.attached(), err)
			}
		})
	}
}

func TestLegacyPickerExplicitRestartUsesRecordedCommandAndDirectory(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failed creation keeps old record"}[fail], func(t *testing.T) {
			host := setupCommandTestHost(t)
			host.sessionState, host.createdID = worker.StateInterrupted, "91AZ"
			if fail {
				host.createError = "launch directory is gone"
			}
			_, _, err := executeCommand(t, Dependencies{DialHost: host.dial, DialControl: host.dial,
				Picker: func(context.Context, PickerInput) (PickerSelection, error) {
					return PickerSelection{HostID: "khI9qfAZ1eqQXe4C2JhMIfS8lwSL_GC5Aef-MsKEYZE", SessionID: "7K3D", Relaunch: true, RecoveryAction: recovery.ActionCommand}, nil
				},
			}, "--raw")
			if fail {
				if err == nil || host.eventCount(protocol.TypeRemove) != 0 || host.attached().Type != "" {
					t.Fatalf("failed creation removed or attached: %v, events %v", err, host.recorded())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if host.create.Cwd != "/work" || !slices.Equal(host.create.Command, []string{"bash"}) {
				t.Fatalf("relaunch create = %#v", host.create)
			}
			if host.actedOn().SessionID != "7K3D" || host.attached().SessionID != "91AZ" || host.attached().LastSeq == nil || *host.attached().LastSeq != 0 {
				t.Fatalf("relaunch removed %#v and attached %#v", host.actedOn(), host.attached())
			}
		})
	}
}

func TestOfflineForgetLeavesDurableMarkerAndHidesLocalRecord(t *testing.T) {
	setupCommandTestHost(t)
	dir, err := paths.SessionDir("7K3D")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := worker.Meta{Reservation: &session.Reservation{ID: "7K3D", Instance: "0123456789abcdef0123456789abcdef", Purpose: session.Generic}, ID: "7K3D", State: worker.StateRunning, Command: []string{"bash"}, Cwd: "/work", CreatedAt: commandTestTime}
	if err := worker.WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	current := Session{Meta: meta, Dir: dir}
	for range 2 {
		if err := forgetLocalSession(context.Background(), current); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(paths.Forgotten(dir)); err != nil {
		t.Fatal(err)
	}
	rows, err := List()
	if err != nil || len(rows) != 0 {
		t.Fatalf("forgotten session remains visible: %#v, %v", rows, err)
	}
}

func TestLocalPickerPreservesAttachmentActivity(t *testing.T) {
	setupCommandTestHost(t)
	dir, err := paths.SessionDir("7K3D")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	attached := commandTestTime.Add(time.Hour)
	meta := worker.Meta{ID: "7K3D", State: worker.StateDetached, Command: []string{"bash"}, Cwd: "/work", CreatedAt: commandTestTime, LastAttachedAt: &attached}
	if err := worker.WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	rows, err := localSessionRows()
	if err != nil || len(rows) != 1 || rows[0].LastAttachedAt == nil || !rows[0].LastAttachedAt.Equal(attached) {
		t.Fatalf("local picker activity = %+v, %v", rows, err)
	}
	rows = windowSessionRows(append(rows, protocol.SessionInfo{ID: "NEW", State: rows[0].State, CreatedAt: attached.Add(-time.Minute)}))
	if rows[0].ID != "7K3D" {
		t.Fatalf("window resume order = %+v", rows)
	}
}

func TestWindowSessionRowsOrdersByUpdateAcrossStates(t *testing.T) {
	source := []protocol.SessionInfo{
		{ID: "DETACHED", State: worker.StateDetached, CreatedAt: commandTestTime},
		{ID: "INTERRUPTED", State: worker.StateInterrupted, CreatedAt: commandTestTime.Add(-time.Hour),
			Recovery: &recovery.Record{CheckpointAt: commandTestTime.Add(time.Minute)}},
		{ID: "RUNNING", State: worker.StateRunning, CreatedAt: commandTestTime.Add(-2 * time.Hour),
			Recovery: &recovery.Record{CheckpointAt: commandTestTime.Add(2 * time.Minute)}},
		{ID: "EXITED", State: worker.StateExited, CreatedAt: commandTestTime.Add(3 * time.Minute)},
	}
	rows := windowSessionRows(source)
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if !slices.Equal(ids, []string{"RUNNING", "INTERRUPTED", "DETACHED"}) {
		t.Fatalf("window rows = %v", ids)
	}
	if source[0].ID != "DETACHED" {
		t.Fatal("window ordering mutated the source catalog")
	}
}

func TestWindowSessionRowsExcludePreviousAttemptsWhileReplacementExists(t *testing.T) {
	source := protocol.SessionInfo{ID: "Q8ME", State: worker.StateInterrupted, ReplacementID: "91AZ"}
	replacement := protocol.SessionInfo{ID: source.ReplacementID, State: worker.StateExited}
	rows := []protocol.SessionInfo{source, replacement}
	if got := windowSessionRows(rows); len(got) != 0 {
		t.Fatalf("window offered %s after its replacement exited", got[0].ID)
	}
	rows[1].State = worker.StateRunning
	if got := windowSessionRows(rows); len(got) != 1 || got[0].ID != replacement.ID {
		t.Fatal("only the running replacement belongs in the window")
	}
	if got := windowSessionRows(rows[:1]); len(got) != 1 || got[0].ID != source.ID {
		t.Fatal("window dropped the source after its replacement disappeared")
	}
}

func TestLeaveKeyCannotShadowDefaultInnerDetach(t *testing.T) {
	command := NewCommand(Dependencies{})
	if err := command.PersistentFlags().Set("leave-key", "ctrl+]"); err != nil {
		t.Fatal(err)
	}
	app := &application{}
	if _, err := app.attachmentOptions(command.Command, "", false); err == nil {
		t.Fatal("leave-all was allowed to shadow the default detach key")
	}
	if _, err := app.attachmentOptions(command.Command, "", true); err != nil {
		t.Fatalf("raw input should ignore key collisions: %v", err)
	}
}
