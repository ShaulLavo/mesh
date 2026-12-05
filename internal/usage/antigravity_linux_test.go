//go:build linux

package usage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/oneshot"
)

func writeAntigravityFixture(t *testing.T, content string) string {
	t.Helper()
	executable := filepath.Join(t.TempDir(), "agy-fixture")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\n"+content+"\n"), 0o700); err != nil { //nolint:gosec // Run the executable fixture from its private test directory.
		t.Fatal(err)
	}
	return executable
}

func TestAntigravityReaderUsesGuardedQuotaCommand(t *testing.T) {
	t.Setenv("MESH_AGY_FIXTURE_SECRET", "private-parent-value")
	executable := writeAntigravityFixture(t, `
test "$#" -eq 2 && test "$1" = usage && test "$2" = --json || exit 31
test "$PATH" = "$PWD" && test "$TMPDIR" = "$PWD" && test -n "$HOME" || exit 32
test -z "${MESH_AGY_FIXTURE_SECRET-}" || exit 33
test "$BROWSER" = "$PWD/open" && test -x "$PWD/xdg-open" && test -x "$PWD/gio" || exit 34
if test -t 0 || test -t 1 || test -t 2; then exit 35; fi
if ( : </dev/tty ) 2>/dev/null; then exit 36; fi
if IFS= read -r ignored; then exit 37; fi
printf '%s' '`+antigravityTestReport+`'
`)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var started launchIdentity
	accounts, err := readAntigravity(ctx, executable, func(launch launchIdentity) error {
		started = launch
		return nil
	})
	assertProviderRows(t, accounts, err)
	if started.PID <= 0 || started.StartedAt.IsZero() || len(accounts[0].Windows) != 4 {
		t.Fatalf("successful read did not record launch and windows: %+v", started)
	}
}

func TestAntigravityObserverRecognizesSplitAuthEvidence(t *testing.T) {
	var auth antigravityAuthObserver
	if auth.observe("stdout", []byte("You are currently not ")) || auth.observe("stderr", []byte("signed in")) {
		t.Fatal("observer merged separate streams")
	}
	if !auth.observe("stdout", []byte("signed in")) || !auth.detected() {
		t.Fatal("observer missed a split auth message")
	}
}

func TestAntigravityAuthEvidenceWinsOverOutputAndExit(t *testing.T) {
	for name, body := range map[string]string{
		"signed out with valid stdout": `printf '%s' '` + antigravityTestReport + `'; printf '%s' 'You are currently '; printf '%s' 'not signed in'; exec /bin/sleep 30`,
		"refresh beyond capture":       `printf '%70000s' x >&2; printf '%s' 'Refreshing OAuth access token' >&2; exit 17`,
		"browser blocked":              `xdg-open 'https://example.invalid/fixture'; exit 5`,
	} {
		t.Run(name, func(t *testing.T) {
			executable := writeAntigravityFixture(t, body)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			accounts, err := readAntigravity(ctx, executable, acceptAntigravityFixtureLaunch)
			if !errors.Is(err, ErrNeedsLogin) || len(accounts) != 0 {
				t.Fatalf("auth evidence did not override the result: %v", err)
			}
		})
	}
}

func acceptAntigravityFixtureLaunch(launchIdentity) error { return nil }

func TestAntigravityReaderRejectsOversizeOutput(t *testing.T) {
	executable := writeAntigravityFixture(t, `printf '%70000s' x; printf '%s' '`+antigravityTestReport+`'`)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	accounts, err := readAntigravity(ctx, executable, acceptAntigravityFixtureLaunch)
	if !errors.Is(err, errProviderPayload) || len(accounts) != 0 {
		t.Fatalf("oversize report was accepted: %v", err)
	}
}

func TestAntigravityReaderStopsTimedOutCommand(t *testing.T) {
	executable := writeAntigravityFixture(t, `exec /bin/sleep 30`)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var auth antigravityAuthObserver
	spec := oneshot.Spec{
		Path: executable, Args: []string{executable, "usage", "--json"},
		Env: []string{}, OutputBytes: antigravityOutputLimit, Timeout: 100 * time.Millisecond,
		ParentDeath: true, Observe: auth.observe,
	}
	accounts, err := runAntigravityUsage(ctx, spec, &auth, acceptAntigravityFixtureLaunch)
	if !errors.Is(err, errProviderRequest) || len(accounts) != 0 {
		t.Fatalf("timed-out probe was accepted: %v", err)
	}
}

func TestAntigravityReaderStopsAndJoinsWhenLaunchWriteFails(t *testing.T) {
	executable := writeAntigravityFixture(t, `exec /bin/sleep 30`)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var started launchIdentity
	var before bool
	var beforeErr error
	accounts, err := readAntigravity(ctx, executable, func(launch launchIdentity) error {
		started = launch
		before, beforeErr = antigravityProcessGone(launch.PID, launch.StartTicks)
		return errors.New("fixture-private-write-error")
	})
	if before || beforeErr != nil {
		t.Fatalf("fixture did not reach the launch write with a live probe: gone=%t err=%v", before, beforeErr)
	}
	if !errors.Is(err, errProbeUnsettled) || len(accounts) != 0 || strings.Contains(err.Error(), "fixture-private") {
		t.Fatalf("failed launch write published output or a raw error: %v", err)
	}
	if gone, err := antigravityProcessGone(started.PID, started.StartTicks); !gone || err != nil {
		t.Fatalf("probe survived failed launch write: gone=%t err=%v", gone, err)
	}
}

func TestAntigravityReaderRefusesSetIDExecutable(t *testing.T) {
	executable := writeAntigravityFixture(t, "exit 3")
	if err := os.Chmod(executable, 0o700|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	accounts, err := readAntigravity(t.Context(), executable, func(launchIdentity) error {
		t.Error("set-ID fixture reached launch")
		return nil
	})
	if !errors.Is(err, errProviderState) || len(accounts) != 0 {
		t.Fatalf("set-ID executable was not refused: %v", err)
	}
}

func TestAntigravityProcessIdentityRefusesLiveAndUnknown(t *testing.T) {
	pid := os.Getpid()
	current, err := antigravityProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if gone, err := antigravityProcessGone(pid, current.ticks); gone || err != nil {
		t.Fatalf("live current PID misclassified: gone=%t err=%v", gone, err)
	}
	if gone, err := antigravityProcessGone(pid, 0); gone || err == nil {
		t.Fatalf("unknown birth ticks accepted: gone=%t err=%v", gone, err)
	}
	if gone, err := antigravityProcessGone(pid, current.ticks+1); !gone || err != nil {
		t.Fatalf("different birth on an occupied PID misclassified: gone=%t err=%v", gone, err)
	}
}

func TestAntigravityProcessStatRecognizesZombieAndCommandDelimiters(t *testing.T) {
	makeStat := func(state string) string {
		return "123 (has ) delimiter) " + state + strings.Repeat(" 1", 18) + " 7719"
	}
	for _, state := range []string{"S", "R", "Z"} {
		process, err := parseAntigravityProcess(makeStat(state))
		if err != nil || process.ticks != 7719 || process.exited != (state == "Z") {
			t.Fatalf("parse of state %s: %+v %v", state, process, err)
		}
	}
	if _, err := parseAntigravityProcess("123 (incomplete) S 1"); err == nil {
		t.Fatal("incomplete process identity accepted")
	}
}

func TestAntigravityAuthEvidenceSurvivesRejectedLaunchWrite(t *testing.T) {
	executable := writeAntigravityFixture(t, `printf '%s' 'Select login method:' >&2; exec /bin/sleep 30`)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var auth antigravityAuthObserver
	evidence := make(chan struct{})
	notify := sync.OnceFunc(func() { close(evidence) })
	spec := oneshot.Spec{
		Path: executable, Args: []string{executable, "usage", "--json"}, Env: []string{},
		OutputBytes: antigravityOutputLimit, Timeout: providerTimeout, ParentDeath: true,
		Observe: func(stream string, chunk []byte) bool {
			if !auth.observe(stream, chunk) {
				return false
			}
			notify()
			return true
		},
	}
	accounts, err := runAntigravityUsage(ctx, spec, &auth, func(launchIdentity) error {
		select {
		case <-evidence:
			return errors.New("fixture-private-write-error")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if !errors.Is(err, errProbeUnsettled) || !errors.Is(err, ErrNeedsLogin) || len(accounts) != 0 || strings.Contains(err.Error(), "fixture-private") {
		t.Fatalf("auth evidence or launch fence was lost: %v", err)
	}
}
