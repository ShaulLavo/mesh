package recovery

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/agentresume"
)

func forgetReplacement(t *testing.T, cfg Config, runtime *transactionRuntime, id string) {
	t.Helper()
	delete(runtime.sources, id)
	if err := os.RemoveAll(filepath.Join(cfg.SessionsDir, id)); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryAfterReplacementWasForgottenStartsAnother(t *testing.T) {
	for _, action := range []Action{ActionDefault, ActionShell, ActionCommand} {
		for _, boot := range []string{"test-boot", "next-boot"} {
			t.Run(string(action)+"/"+boot, func(t *testing.T) { testRecoveryAfterForget(t, action, boot) })
		}
	}
}

func testRecoveryAfterForget(t *testing.T, action Action, boot string) {
	t.Helper()
	cfg, runtime := transactionFixture(t)
	cfg.BootID = runtime.boot
	first, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D"})
	if err != nil {
		t.Fatal(err)
	}
	ended := runtime.sources[first.SessionID]
	ended.State = "exited"
	runtime.sources[first.SessionID] = ended
	kept, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D", Action: action})
	if err != nil || !kept.Existing || kept.SessionID != first.SessionID || len(runtime.launches) != 1 {
		t.Fatalf("remembered replacement = %+v %v, launches=%d", kept, err, len(runtime.launches))
	}

	forgetReplacement(t, cfg, runtime, first.SessionID)
	cfg.BootID, runtime.boot = boot, boot
	next, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D", Action: action})
	if err != nil || next.Existing || next.SessionID == first.SessionID || len(runtime.launches) != 2 {
		t.Fatalf("recovery after forget = %+v %v, launches=%d", next, err, len(runtime.launches))
	}
	again, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D", Action: action})
	if err != nil || !again.Existing || again.SessionID != next.SessionID || len(runtime.launches) != 2 {
		t.Fatalf("retry = %+v %v, launches=%d", again, err, len(runtime.launches))
	}
}

// Without the replacement's published record nothing shows that it ended.
func TestRecoveryUncertainLaunchStaysProtectedWithoutItsSession(t *testing.T) {
	cfg, runtime := transactionFixture(t)
	cfg.BootID = runtime.boot
	runtime.launchError = errors.New("reply lost")
	for range 2 {
		if _, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D"}); !errors.Is(err, ErrUncertain) {
			t.Fatalf("uncertain launch = %v", err)
		}
		forgetReplacement(t, cfg, runtime, runtime.launches[0].ID)
	}
	if len(runtime.launches) != 1 {
		t.Fatalf("uncertain launch ran %d times", len(runtime.launches))
	}
}

func TestForgottenConversationResumesAgainOnlyAfterItEnded(t *testing.T) {
	for _, action := range []Action{ActionDefault, ActionAgent, ActionShell} {
		t.Run(string(action), func(t *testing.T) { testForgottenConversation(t, action) })
	}
}

func testForgottenConversation(t *testing.T, action Action) {
	t.Helper()
	cfg, runtime, record := agentTransactionFixture(t)
	cfg.BootID = runtime.boot
	first := mustRecover(t, cfg, "7K3D", ActionDefault)
	resumed := runtime.sources[first.SessionID]
	resumed.AgentResume = &agentresume.Receipt{SourceSessionID: "7K3D", Provider: record.Agent.Provider,
		ConversationID: record.Agent.ConversationID, InvocationToken: "replacement-token", VerifiedAt: time.Now()}
	resumed.State = "interrupted"
	runtime.sources[first.SessionID] = resumed
	if verified := mustRecover(t, cfg, "7K3D", ActionDefault); verified.AgentStatus != "verified" {
		t.Fatalf("verified replacement = %+v", verified)
	}
	if _, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D", Action: ActionShell}); err == nil {
		t.Fatal("a shell started beside the source's agent replacement")
	}
	later := mustRecover(t, cfg, first.SessionID, ActionCommand)
	forgetReplacement(t, cfg, runtime, first.SessionID)
	if got := mustRecover(t, cfg, "7K3D", action); got.SessionID != later.SessionID || len(runtime.launches) != 2 {
		t.Fatalf("recovery beside the live conversation = %+v, launches=%d", got, len(runtime.launches))
	}

	forgetReplacement(t, cfg, runtime, later.SessionID)
	next := mustRecover(t, cfg, "7K3D", action)
	if next.Existing || len(runtime.launches) != 3 || (runtime.launches[2].Agent == nil) != (action == ActionShell) {
		t.Fatalf("recovery after every attempt was forgotten = %+v", next)
	}
	if id, err := ReplacementID(filepath.Join(cfg.SessionsDir, "7K3D"), cfg.HostID, "7K3D"); err != nil || id != next.SessionID {
		t.Fatalf("source points at %q (%v), want %s", id, err, next.SessionID)
	}
}
