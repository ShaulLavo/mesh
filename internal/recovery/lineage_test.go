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
		if !errors.Is(err, ErrLineageUnclear) || !strings.Contains(err.Error(), "start a new session now") {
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

// olderAttempts leaves a chain as a Mesh without lineage files recorded it.
func olderAttempts(t *testing.T, cfg Config, attempts []string) {
	t.Helper()
	for _, id := range attempts {
		if err := os.Remove(filepath.Join(cfg.SessionsDir, id, lineageName)); err != nil {
			t.Fatal(err)
		}
	}
}

// One forgotten link of an older chain is still named from both sides.
func TestOlderAttemptIsReachedAcrossOneForgottenLink(t *testing.T) {
	for _, action := range []Action{ActionAgent, ActionCommand} {
		for _, last := range []string{"detached", "interrupted", "exited"} {
			t.Run(string(action)+"/"+last, func(t *testing.T) { testOlderAttempt(t, action, last) })
		}
	}
}

func testOlderAttempt(t *testing.T, action Action, last string) {
	t.Helper()
	cfg, runtime, _ := agentTransactionFixture(t)
	cfg.BootID = runtime.boot
	first := mustRecover(t, cfg, "7K3D", action).SessionID
	confirmConversation(t, cfg, runtime, "7K3D", first)
	setAttemptState(runtime, first, "interrupted")
	latest := mustRecover(t, cfg, first, action).SessionID
	confirmConversation(t, cfg, runtime, first, latest)
	olderAttempts(t, cfg, []string{first, latest})
	forgetReplacement(t, cfg, runtime, first)
	setAttemptState(runtime, latest, last)
	if last != "detached" {
		cfg.BootID, runtime.boot = "next-boot", "next-boot"
	}
	if got := mustRecover(t, cfg, "7K3D", action); got.SessionID != latest || !got.Existing || len(runtime.launches) != 2 {
		t.Fatalf("recovery across the forgotten link = %+v, launches=%d, want %s", got, len(runtime.launches), latest)
	}
	if got, err := follow(t.Context(), cfg, action); err != nil || len(liveAttempts(runtime)) > 1 {
		t.Fatalf("recovery = %+v %v, live=%v", got, err, liveAttempts(runtime))
	}
}

// confirmConversation records what a resumed agent's first hook does.
func confirmConversation(t *testing.T, cfg Config, runtime *transactionRuntime, from, id string) {
	t.Helper()
	launch := runtime.launches[len(runtime.launches)-1]
	if launch.ID != id || launch.Agent == nil {
		return
	}
	recipe := *launch.Agent
	recipe.InvocationToken, recipe.Lifecycle = "token-"+id, agentresume.Active
	receipt := &agentresume.Receipt{SourceSessionID: from, Provider: recipe.Provider,
		ConversationID: recipe.ConversationID, InvocationToken: recipe.InvocationToken, VerifiedAt: time.Now()}
	source := runtime.sources[id]
	source.AgentResume = receipt
	runtime.sources[id] = source
	record := fallbackRecord(cfg.HostID, source)
	record.Shell, record.CheckpointAt = "/bin/sh", time.Now()
	record.Agent, record.AgentResume = &recipe, receipt
	if err := Write(filepath.Join(cfg.SessionsDir, id), record); err != nil {
		t.Fatal(err)
	}
	if verified := mustRecover(t, cfg, from, ActionAgent); verified.AgentStatus != "verified" {
		t.Fatalf("confirmed replacement = %+v", verified)
	}
}

// Two forgotten links in a row leave an older attempt without any name in
// common with its source. It may still be recovered, so it blocks until it is
// forgotten too, whatever its state.
func TestOlderAttemptOfUnknownOriginBlocksUntilItIsForgotten(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	cfg.BootID = runtime.boot
	attempts := recoveryChain(t, cfg, runtime, 3, ActionCommand)
	olderAttempts(t, cfg, attempts)
	if chain := readLineage(cfg, attempts[2], nil); chain.Broken || len(chain.Sessions) != 3 {
		t.Fatalf("lineage read from metadata = %+v", chain)
	}
	forgetReplacement(t, cfg, runtime, attempts[0])
	forgetReplacement(t, cfg, runtime, attempts[1])
	for _, state := range []string{"running", "detached", "interrupted", "exited"} {
		setAttemptState(runtime, attempts[2], state)
		_, err := follow(t.Context(), cfg, ActionCommand)
		if !errors.Is(err, ErrLineageUnclear) || len(runtime.launches) != 3 {
			t.Fatalf("recovery beside an attempt of unknown origin that is %s = %v", state, err)
		}
		if message := err.Error(); !strings.Contains(message, attempts[2]) || !strings.Contains(message, "unrelated") || strings.Contains(message, "mesh kill") {
			t.Fatalf("refusal while it is %s = %q", state, message)
		}
	}
	forgetReplacement(t, cfg, runtime, attempts[2])
	if got := mustRecover(t, cfg, "7K3D", ActionCommand); got.Existing || len(runtime.launches) != 4 {
		t.Fatalf("recovery after it was forgotten = %+v", got)
	}
}

// A shell that only came from the same source does not hold its conversation.
func TestConversationResumesBesideLaterShells(t *testing.T) {
	for _, second := range []Action{ActionShell, ActionCommand} {
		for _, last := range []string{"detached", "exited"} {
			t.Run(string(second)+"/"+last, func(t *testing.T) { testConversationBesideShell(t, second, last) })
		}
	}
}

func testConversationBesideShell(t *testing.T, second Action, last string) {
	t.Helper()
	cfg, runtime, record := agentTransactionFixture(t)
	cfg.BootID = runtime.boot
	shell := mustRecover(t, cfg, "7K3D", ActionShell).SessionID
	setAttemptState(runtime, shell, "interrupted")
	later := mustRecover(t, cfg, shell, second).SessionID
	setAttemptState(runtime, later, last)
	forgetReplacement(t, cfg, runtime, shell)
	if got := mustRecover(t, cfg, "7K3D", ActionShell); got.SessionID != later {
		t.Fatalf("shell recovery = %+v, want %s", got, later)
	}
	got := mustRecover(t, cfg, "7K3D", ActionAgent)
	resumed := runtime.launches[len(runtime.launches)-1]
	if got.Existing || resumed.ID != got.SessionID || resumed.Agent == nil || resumed.Agent.ConversationID != record.Agent.ConversationID {
		t.Fatalf("agent recovery beside a shell = %+v, last launch %+v", got, resumed)
	}
}

// Someone may have resumed the conversation inside a later shell.
func TestConversationHeldByALaterShellIsNotResumedAgain(t *testing.T) {
	cfg, runtime, record := agentTransactionFixture(t)
	cfg.BootID = runtime.boot
	shell := mustRecover(t, cfg, "7K3D", ActionShell).SessionID
	setAttemptState(runtime, shell, "interrupted")
	later := mustRecover(t, cfg, shell, ActionShell).SessionID
	held := fallbackRecord(cfg.HostID, runtime.sources[later])
	held.Shell, held.CheckpointAt, held.Agent = "/bin/sh", time.Now(), record.Agent
	if err := Write(filepath.Join(cfg.SessionsDir, later), held); err != nil {
		t.Fatal(err)
	}
	forgetReplacement(t, cfg, runtime, shell)
	if got := mustRecover(t, cfg, "7K3D", ActionAgent); got.SessionID != later || len(runtime.launches) != 2 {
		t.Fatalf("agent recovery = %+v, launches=%d, want %s", got, len(runtime.launches), later)
	}
}

// Another recovery that is still writing its lineage, or crashed there, has
// not named its attempt yet, so nothing can have started it.
func TestUnfinishedLineageOfAnotherRecoveryDoesNotBlock(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	cfg.BootID = runtime.boot
	forgetReplacement(t, cfg, runtime, mustRecover(t, cfg, "7K3D", ActionCommand).SessionID)
	ref, err := runtime.Reserve(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.SessionsDir, ref.ID)
	if err := writeTransaction(dir, ".reservation", ref); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, lineageName+temporarySuffix), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := mustRecover(t, cfg, "7K3D", ActionCommand); got.Existing || got.SessionID == ref.ID {
		t.Fatalf("recovery beside an unfinished one = %+v", got)
	}
}

func TestLineageIgnoresAnotherSessionUnderTheSameID(t *testing.T) {
	chain := lineage{Sessions: []ancestor{{ID: "91AZ"}, {ID: "7K3D", Instance: "old"}}}
	if !chain.includes(ancestor{ID: "7K3D", Instance: "old"}) || !chain.includes(ancestor{ID: "7K3D"}) {
		t.Fatal("lineage lost its own source")
	}
	if chain.includes(ancestor{ID: "7K3D", Instance: "new"}) {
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
