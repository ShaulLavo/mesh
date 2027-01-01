package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/agentresume"
	"github.com/shaul/mesh/internal/paths"
)

// forgetEnded forgets a session the way Mesh does after it has shown that the
// session ended.
func forgetEnded(t *testing.T, cfg Config, runtime *transactionRuntime, id string) {
	t.Helper()
	if err := SettleEnded(t.Context(), cfg.SessionsDir, cfg.HostID, id); err != nil {
		t.Fatal(err)
	}
	forgetReplacement(t, cfg, runtime, id)
}

// An agent claim stays open until someone asks again, whether or not the
// replacement confirmed its conversation.
func TestConversationResumesAfterItsReplacementEndedAndWasForgotten(t *testing.T) {
	for _, boot := range []string{"test-boot", "next-boot"} {
		t.Run(boot, func(t *testing.T) { testSettledConversation(t, boot) })
	}
}

func testSettledConversation(t *testing.T, boot string) {
	t.Helper()
	cfg, runtime, record := agentTransactionFixture(t)
	cfg.BootID = runtime.boot
	first := mustRecover(t, cfg, "7K3D", ActionAgent)
	setAttemptState(runtime, first.SessionID, "interrupted")
	forgetEnded(t, cfg, runtime, first.SessionID)
	cfg.BootID, runtime.boot = boot, boot
	next := mustRecover(t, cfg, "7K3D", ActionAgent)
	if next.Existing || next.SessionID == first.SessionID || len(runtime.launches) != 2 {
		t.Fatalf("recovery after forget = %+v, launches=%d", next, len(runtime.launches))
	}
	if resumed := runtime.launches[1].Agent; resumed == nil || resumed.ConversationID != record.Agent.ConversationID {
		t.Fatalf("second launch = %+v", runtime.launches[1])
	}
}

func TestLostReplyIsSettledWhenTheReplacementIsForgotten(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	runtime.launchError, runtime.publishBeforeError = errors.New("reply lost"), true
	if _, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D"}); !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
	runtime.launchError = nil
	forgetEnded(t, cfg, runtime, runtime.launches[0].ID)
	if got := mustRecover(t, cfg, "7K3D", ActionDefault); got.Existing || len(runtime.launches) != 2 {
		t.Fatalf("recovery after forget = %+v", got)
	}
}

// Only the exact published replacement answers for the claim that started it.
func TestSettlingKeepsAClaimItCannotProve(t *testing.T) {
	for name, change := range map[string]func(dir string) error{
		"not published":     func(dir string) error { return os.WriteFile(paths.Launching(dir), nil, 0o600) },
		"another instance":  changeInstance,
		"without a session": func(dir string) error { return os.Remove(paths.Meta(dir)) },
	} {
		t.Run(name, func(t *testing.T) { testUnprovenClaim(t, change) })
	}
}

// changeInstance leaves a later session that got the same ID.
func changeInstance(dir string) error {
	var meta map[string]any
	if err := readTransaction(paths.Meta(dir), &meta); err != nil {
		return err
	}
	reservation, ok := meta["reservation"].(map[string]any)
	if !ok {
		return errors.New("fixture metadata has no reservation")
	}
	reservation["instance"] = "fedcba9876543210fedcba9876543210"
	return writeTransaction(dir, filepath.Base(paths.Meta(dir)), meta)
}

func testUnprovenClaim(t *testing.T, change func(dir string) error) {
	t.Helper()
	cfg, runtime := transactionFixture(t)
	runtime.launchError, runtime.publishBeforeError = errors.New("reply lost"), true
	if _, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D"}); !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
	id := runtime.launches[0].ID
	if err := change(filepath.Join(cfg.SessionsDir, id)); err != nil {
		t.Fatal(err)
	}
	forgetEnded(t, cfg, runtime, id)
	if _, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D"}); !errors.Is(err, ErrUncertain) || len(runtime.launches) != 1 {
		t.Fatalf("recovery after an unproven end = %v, launches=%d", err, len(runtime.launches))
	}
}

// A busy source keeps the fact available: Forget reports it and can be retried.
func TestSettlingWaitsForTheSourcesRecovery(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	runtime.launchError, runtime.publishBeforeError = errors.New("reply lost"), true
	if _, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D"}); !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
	unlock, err := lockSource(t.Context(), filepath.Join(cfg.SessionsDir, "7K3D"))
	if err != nil {
		t.Fatal(err)
	}
	busy, cancel := context.WithCancel(t.Context())
	cancel()
	id := runtime.launches[0].ID
	if err := SettleEnded(busy, cfg.SessionsDir, cfg.HostID, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("settling a busy source = %v", err)
	}
	unlock()
	if err := SettleEnded(t.Context(), cfg.SessionsDir, cfg.HostID, id); err != nil {
		t.Fatal(err)
	}
}

// Forget can fail after it settled the claim. The session is then still
// listed, and ending is not the same as confirming the conversation.
func TestSettlingDoesNotConfirmAConversation(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirmed %t", confirmed), func(t *testing.T) { testSettledStatus(t, confirmed) })
	}
}

func testSettledStatus(t *testing.T, confirmed bool) {
	t.Helper()
	cfg, runtime, record := agentTransactionFixture(t)
	id := mustRecover(t, cfg, "7K3D", ActionAgent).SessionID
	ended := runtime.sources[id]
	ended.State = "exited"
	want := "unverified"
	if confirmed {
		want = "verified"
		ended.AgentResume = &agentresume.Receipt{SourceSessionID: "7K3D", Provider: record.Agent.Provider,
			ConversationID: record.Agent.ConversationID, InvocationToken: "replacement-token", VerifiedAt: time.Now()}
	}
	runtime.sources[id] = ended
	if err := SettleEnded(t.Context(), cfg.SessionsDir, cfg.HostID, id); err != nil {
		t.Fatal(err)
	}
	if status := AgentStatus(cfg.SessionsDir, cfg.HostID, "7K3D", id, ended.AgentResume); status != want {
		t.Errorf("listed status = %q, want %q", status, want)
	}
	if got := mustRecover(t, cfg, "7K3D", ActionAgent); got.SessionID != id || got.AgentStatus != want {
		t.Errorf("recovery status = %+v, want %q", got, want)
	}
}
