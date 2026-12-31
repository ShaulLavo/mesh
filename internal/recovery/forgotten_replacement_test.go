package recovery

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestForgottenConversationIsNotResumedTwiceButAllowsAShell(t *testing.T) {
	cfg, runtime, record := agentTransactionFixture(t)
	first, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D"})
	if err != nil {
		t.Fatal(err)
	}
	resumed := runtime.sources[first.SessionID]
	resumed.State = "exited"
	resumed.AgentResume = &agentresume.Receipt{SourceSessionID: "7K3D", Provider: record.Agent.Provider,
		ConversationID: record.Agent.ConversationID, InvocationToken: "replacement-token", VerifiedAt: time.Now()}
	runtime.sources[first.SessionID] = resumed
	if verified, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D"}); err != nil || verified.AgentStatus != "verified" {
		t.Fatalf("verified replacement = %+v %v", verified, err)
	}
	if _, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D", Action: ActionShell}); err == nil {
		t.Fatal("a shell started beside the source's agent replacement")
	}

	forgetReplacement(t, cfg, runtime, first.SessionID)
	for _, action := range []Action{ActionDefault, ActionAgent} {
		_, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D", Action: action})
		if !errors.Is(err, ErrReplacementForgotten) || !strings.Contains(err.Error(), "mesh recover 7K3D --shell") {
			t.Fatalf("%q after forget = %v", action, err)
		}
	}
	shell, err := Recover(t.Context(), cfg, Request{SessionID: "7K3D", Action: ActionShell})
	if err != nil || shell.Existing || len(runtime.launches) != 2 || runtime.launches[1].Agent != nil {
		t.Fatalf("shell after forget = %+v %v", shell, err)
	}
	id, err := ReplacementID(filepath.Join(cfg.SessionsDir, "7K3D"), cfg.HostID, "7K3D")
	if err != nil || id != shell.SessionID {
		t.Fatalf("source points at %q (%v), want the shell %s", id, err, shell.SessionID)
	}
}
