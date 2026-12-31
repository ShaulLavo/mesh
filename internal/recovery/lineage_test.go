package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/agentresume"
	"github.com/shaul/mesh/internal/session"
)

func mustRecover(t *testing.T, cfg Config, id string, action Action) Result {
	t.Helper()
	result, err := Recover(t.Context(), cfg, Request{SessionID: id, Action: action})
	if err != nil {
		t.Fatalf("recover %s %q: %v", id, action, err)
	}
	return result
}

// follow recovers 7K3D like the client does, through interrupted attempts.
func follow(ctx context.Context, cfg Config, action Action) (Result, error) {
	id := "7K3D"
	for range 10 {
		result, err := Recover(ctx, cfg, Request{SessionID: id, Action: action})
		if err != nil || !result.Existing || result.State != "interrupted" {
			return result, err
		}
		id = result.SessionID
	}
	return Result{}, errors.New("recovery did not settle")
}

func setAttemptState(runtime *transactionRuntime, id, state string) {
	source := runtime.sources[id]
	source.State = state
	runtime.sources[id] = source
}

// recoveryChain interrupts and recovers attempts in turn. The last one lives.
func recoveryChain(t *testing.T, cfg Config, runtime *transactionRuntime, links int, action Action) []string {
	t.Helper()
	id := "7K3D"
	var attempts []string
	for range links {
		if len(attempts) > 0 {
			setAttemptState(runtime, id, "interrupted")
		}
		id = mustRecover(t, cfg, id, action).SessionID
		attempts = append(attempts, id)
	}
	return attempts
}

func liveAttempts(runtime *transactionRuntime) []string {
	var live []string
	for id, source := range runtime.sources {
		if source.Published && liveSource(source) {
			live = append(live, id)
		}
	}
	return live
}

// Every chain of two to four attempts, every set of forgotten attempts, every
// end the last one can have, and every action, before and after a reboot.
func TestRecoveryNeverRunsTwoAttemptsOfOneSource(t *testing.T) {
	for _, action := range []Action{ActionDefault, ActionShell, ActionCommand} {
		for links := 2; links <= 4; links++ {
			for forgotten := range 1 << links {
				for _, last := range []string{"detached", "interrupted", "exited"} {
					for _, boot := range []string{"test-boot", "next-boot"} {
						name := fmt.Sprintf("%s/%d/%b/%s/%s", action, links, forgotten, last, boot)
						t.Run(name, func(t *testing.T) { testForgottenAttempts(t, action, links, forgotten, last, boot) })
					}
				}
			}
		}
	}
}

func testForgottenAttempts(t *testing.T, action Action, links, forgotten int, last, boot string) {
	t.Helper()
	cfg, runtime := transactionFixture(t)
	cfg.BootID = runtime.boot
	attempts := recoveryChain(t, cfg, runtime, links, action)
	end := attempts[links-1]
	if boot != runtime.boot && last == "detached" {
		return // nothing stays live across a reboot
	}
	setAttemptState(runtime, end, last)
	cfg.BootID, runtime.boot = boot, boot
	kept := 0
	for i, id := range attempts {
		if forgotten&(1<<i) == 0 || last == "detached" && id == end {
			kept++
			continue
		}
		forgetReplacement(t, cfg, runtime, id)
	}

	got, err := follow(t.Context(), cfg, action)
	if err != nil {
		t.Fatal(err)
	}
	live := liveAttempts(runtime)
	if last == "detached" && (got.SessionID != end || len(runtime.launches) != links) {
		t.Fatalf("reached %+v with %d launches beside the live %s", got, len(runtime.launches), end)
	}
	if len(live) > 1 {
		t.Fatalf("live attempts = %v", live)
	}
	if kept == 0 && (got.Existing || len(live) != 1) {
		t.Fatalf("recovery after every attempt was forgotten = %+v", got)
	}
}

func TestSavedAgentResumeCommandNeverRunsTwice(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	cfg.BootID = runtime.boot
	resume := &Command{Argv: []string{"claude", "--resume", "conversation"}, Cwd: cfg.SessionsDir}
	if err := ConfigureCommand(t.Context(), cfg, "7K3D", resume); err != nil {
		t.Fatal(err)
	}
	attempts := recoveryChain(t, cfg, runtime, 3, ActionCommand)
	forgetReplacement(t, cfg, runtime, attempts[0])
	forgetReplacement(t, cfg, runtime, attempts[1])
	got := mustRecover(t, cfg, "7K3D", ActionCommand)
	if got.SessionID != attempts[2] || len(runtime.launches) != 3 || !slices.Equal(runtime.launches[0].Command, resume.Argv) {
		t.Fatalf("second resume = %+v, launches %+v", got, runtime.launches)
	}
}

// A launch without a reply may have started. Once its source is forgotten,
// only a new boot shows that it did not survive.
func TestForgottenSourceOfAnUncertainLaunchWaitsForAReboot(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	cfg.BootID = runtime.boot
	attempts := recoveryChain(t, cfg, runtime, 2, ActionCommand)
	setAttemptState(runtime, attempts[1], "interrupted")
	runtime.launchError = errors.New("reply lost")
	if _, err := Recover(t.Context(), cfg, Request{SessionID: attempts[1], Action: ActionCommand}); !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
	runtime.launchError = nil
	forgetReplacement(t, cfg, runtime, attempts[0])
	// The interrupted attempt still answers for its own launch.
	if _, err := follow(t.Context(), cfg, ActionCommand); !errors.Is(err, ErrUncertain) {
		t.Fatalf("uncertain launch below a known attempt = %v", err)
	}
	forgetReplacement(t, cfg, runtime, attempts[1])
	for _, action := range []Action{ActionDefault, ActionShell, ActionCommand} {
		_, err := follow(t.Context(), cfg, action)
		if !errors.Is(err, ErrLineageUnclear) || !strings.Contains(err.Error(), "restart the host") {
			t.Fatalf("%q beside an uncertain launch = %v", action, err)
		}
	}
	cfg.BootID = ""
	if _, err := follow(t.Context(), cfg, ActionShell); !errors.Is(err, ErrLineageUnclear) {
		t.Fatalf("unknown boot = %v", err)
	}
	cfg.BootID, runtime.boot = "next-boot", "next-boot"
	if got := mustRecover(t, cfg, "7K3D", ActionCommand); got.Existing || len(runtime.launches) != 4 {
		t.Fatalf("recovery after reboot = %+v", got)
	}
}

// A crash after the reservation but before the intent leaves an attempt that
// its source does not name, so nothing can have started it.
func TestAbandonedReservationDoesNotBlockItsSource(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	cfg.BootID = runtime.boot
	first := mustRecover(t, cfg, "7K3D", ActionCommand)
	forgetReplacement(t, cfg, runtime, first.SessionID)
	ref, err := runtime.Reserve(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := writeLineage(cfg, runtime.sources["7K3D"], ref.ID); err != nil {
		t.Fatal(err)
	}
	if got := mustRecover(t, cfg, "7K3D", ActionCommand); got.Existing || got.SessionID == ref.ID {
		t.Fatalf("recovery after the crash = %+v", got)
	}
}

type forgettingRuntime struct {
	*transactionRuntime
	forget func()
}

func (r forgettingRuntime) Reserve(ctx context.Context) (session.Reservation, error) {
	ref, err := r.transactionRuntime.Reserve(ctx)
	r.forget()
	return ref, err
}

func TestSourceForgottenDuringRecoveryLaunchesNothing(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	cfg.Runtime = forgettingRuntime{runtime, func() { forgetReplacement(t, cfg, runtime, "7K3D") }}
	if got, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D"}); err == nil || len(runtime.launches) != 0 {
		t.Fatalf("recovery of a forgotten source = %+v %v", got, err)
	}
}

// Sessions recovered before Mesh kept the lineage name only their own source.
func TestAttemptsWithoutLineageBlockOnlyWhileTheyMayBelong(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	cfg.BootID = runtime.boot
	attempts := recoveryChain(t, cfg, runtime, 3, ActionCommand)
	for _, id := range attempts {
		if err := os.Remove(filepath.Join(cfg.SessionsDir, id, lineageName)); err != nil {
			t.Fatal(err)
		}
	}
	if chain := readLineage(cfg, attempts[2], nil); chain.Broken || len(chain.Sessions) != 3 {
		t.Fatalf("lineage read from metadata = %+v", chain)
	}
	forgetReplacement(t, cfg, runtime, attempts[0])
	if got, err := follow(t.Context(), cfg, ActionCommand); !errors.Is(err, ErrLineageUnclear) || !strings.Contains(err.Error(), "mesh kill "+attempts[2]) {
		t.Fatalf("recovery beside an unknown attempt = %+v %v", got, err)
	}
	setAttemptState(runtime, attempts[2], "exited")
	if got := mustRecover(t, cfg, "7K3D", ActionCommand); got.Existing || len(runtime.launches) != 4 {
		t.Fatalf("recovery after it ended = %+v", got)
	}
}

func TestLineageIgnoresAnotherSessionUnderTheSameID(t *testing.T) {
	old := &session.Reservation{ID: "7K3D", Instance: "old"}
	chain := lineage{Sessions: []ancestor{{ID: "91AZ"}, {ID: "7K3D", Instance: "old"}}}
	if !chain.includes(Source{ID: "7K3D", Reservation: old}) || !chain.includes(Source{ID: "7K3D"}) {
		t.Fatal("lineage lost its own source")
	}
	if chain.includes(Source{ID: "7K3D", Reservation: &session.Reservation{ID: "7K3D", Instance: "new"}}) {
		t.Fatal("lineage claimed a later session under the same ID")
	}
}

// A shell whose first launch failed must not start beside an attempt that came
// from the source's other claim.
func TestReservedShellWaitsForTheOtherClaimsAttempts(t *testing.T) {
	cfg, runtime, record := agentTransactionFixture(t)
	cfg.BootID = runtime.boot
	record.Agent.Lifecycle = agentresume.Closed
	record.CheckpointAt = time.Now()
	if err := Write(filepath.Join(cfg.SessionsDir, "7K3D"), record); err != nil {
		t.Fatal(err)
	}
	runtime.launchError = &LaunchFailure{Err: os.ErrPermission}
	if _, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D", Action: ActionShell}); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	runtime.launchError = nil
	conversation := mustRecover(t, cfg, "7K3D", ActionAgent)
	setAttemptState(runtime, conversation.SessionID, "interrupted")
	later := mustRecover(t, cfg, conversation.SessionID, ActionCommand)
	forgetReplacement(t, cfg, runtime, conversation.SessionID)
	launches := len(runtime.launches)
	if got := mustRecover(t, cfg, "7K3D", ActionShell); got.SessionID != later.SessionID || len(runtime.launches) != launches {
		t.Fatalf("reserved shell = %+v, launches %d", got, len(runtime.launches))
	}
}
