package recovery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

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
		"not published": func(dir string) error { return os.WriteFile(paths.Launching(dir), nil, 0o600) },
		"another instance": func(dir string) error {
			return os.WriteFile(paths.Meta(dir), []byte(`{"recoveredFrom":"7K3D","reservation":{"id":"91AZ","instance":"other"}}`), 0o600)
		},
		"without a session": func(dir string) error { return os.Remove(paths.Meta(dir)) },
	} {
		t.Run(name, func(t *testing.T) { testUnprovenClaim(t, change) })
	}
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
