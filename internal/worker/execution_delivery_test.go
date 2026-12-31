package worker

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/session/execution"
)

type executionDeliveryCase struct {
	name, signal   string
	kill, retired  bool
	sendErr        error
	delivery, kind string
}

func TestOnlyDeliveredKillChangesExecutionTermination(t *testing.T) {
	for _, test := range []executionDeliveryCase{
		{name: "retired", kill: true, retired: true, delivery: "already_retired", kind: "exit"},
		{name: "failed", kill: true, sendErr: syscall.ESRCH, delivery: "failed", kind: "exit"},
		{name: "ordinary hangup", signal: "hup", delivery: "delivered", kind: "exit"},
		{name: "delivered", kill: true, delivery: "delivered", kind: "killed"},
	} {
		t.Run(test.name, test.check)
	}
}

func (test executionDeliveryCase) check(t *testing.T) {
	const pid = 1 << 30
	ref := session.Reservation{Instance: "exact"}
	w := &Worker{cfg: Config{Execution: &execution.Binding{Reservation: ref}}, reaped: test.retired}
	w.cmd = &exec.Cmd{Process: &os.Process{Pid: pid}}
	calls := 0
	send := func(group int, sig syscall.Signal) error {
		if group != -pid || sig != syscall.SIGHUP {
			t.Fatalf("group=%d signal=%v", group, sig)
		}
		calls++
		return test.sendErr
	}
	delivery, err := w.deliverProcessSignal(ref.Instance, test.signal, test.kill, send)
	if delivery != test.delivery || !errors.Is(err, test.sendErr) || (calls == 0) != test.retired {
		t.Fatalf("delivery=%q, calls=%d, err=%v", delivery, calls, err)
	}
	// A retry after reaping must preserve any earlier delivery.
	w.reaped = true
	count := calls
	delivery, err = w.deliverProcessSignal(ref.Instance, "", true, send)
	if err != nil || delivery != "already_retired" || calls != count {
		t.Fatalf("late kill: %s, calls=%d, %v", delivery, calls, err)
	}
	if got := w.executionTermination(nil, 0); got.Kind != test.kind || got.Code == nil || *got.Code != 0 {
		t.Fatalf("termination after late kill: %+v, want %s/0", got, test.kind)
	}
	if got := w.executionTermination(nil, -1); got.Kind != "interrupted" {
		t.Fatalf("failed wait: %+v", got)
	}
}
