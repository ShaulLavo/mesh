# Quality and security wave

Status: Approved, 2026-09-30. Not started. Written to be handed to a wave coordinator.

## Outcome

Mesh gets the same guard rails Fregat has, a codebase cleaned by independent audits, and a
hardened attack surface checked by two different models. Every finding is fixed or explicitly
parked with a reason. After the wave:
- One `gates` command blocks new dead code, duplication, deep nesting, unwrapped errors and
  lint findings, in pre-commit and CI.
- Every area of `internal/` has been audited for quality by one Sol run and one Opus run.
- Every attack surface has been audited for security by at least two Sol runs and one Opus run.
- Everything above is fixed, released, and running on every host in the fleet, temporary apps
  (plan [06](06-temporary-apps.md), T29) included.

## How to run it

Run it with the `orchestrate` skill (`~/.agents/skills/orchestrate`), which sits on poteto mode.
The coordinator plans, steers design calls, merges and releases. Agents implement and review.

- **Models:** Sol (GPT 6.1 Sol, native `sol` subagent) does most audits, implementation and
  reviews. Opus subagents take the second audit pass, taste-heavy refactors, and any unit Sol
  failed twice. Check usage with `bun ~/.agents/skills/orchestrate/scripts/usage.ts` before each
  launch batch.
- **Two eyes:** every audit area gets runs from both models, launched independently with the
  same brief and without seeing each other's output. Every security fix is reviewed by the other
  model from the one that wrote it.
- **Pace:** at most 4 live agents unless the owner raises it. Launch in small batches; bursts
  hit rate limits.
- **Machine:** heavy commands (`go test -race ./...`, `scripts/verify.sh`, builds) go through
  `/work/tmp/wave-heavy/run.sh`. Do not run test-heavy lanes while a Fregat input-latency
  calibration is running on this host: CPU load corrupts its measurements. Audits are read-only
  and may run alongside it.
- **Ledger:** `/work/reports/mesh-wave/` holds the checklist, events log, audit reports,
  findings table and handoff.
- **Every brief restates:** `CLAUDE.md`'s six invariants, `docs/plan/01-decisions.md`, "all
  integration scripts stay green", "no `internal/protocol` rename", and "no new dependency
  without a line of justification".

This wave's own agents run inside Mesh sessions on this host. A daemon upgrade on this host is a
live test of invariant 3. Update the other hosts first; this host goes last, with the rollback
binary in place.

## Phase 0: baseline

1. Main CI green (`ci.yml`: vet, race tests, `verify.sh`, golangci-lint, govulncheck).
2. Record the baseline in the ledger: head SHA, test counts, `verify.sh` duration, golangci
   findings count, govulncheck output, and binary size.
3. Read `docs/plan/00-overview.md`, `01-decisions.md`, `02-status.md` and the task briefs of any
   area a lane will touch.

## Phase 1: toolchain gates

One lane (Sol, high). Fregat's `bun run gates` is the model: one command, run in pre-commit and
CI, with allow-lists that carry a reason for every entry.

| Fregat gate | Mesh equivalent |
|---|---|
| knip (unused code) | `deadcode` (golang.org/x/tools/cmd/deadcode) over `./cmd/...`, plus golangci `unused` and `unparam` |
| dupes, dupes:functions | golangci `dupl`, plus `goconst` |
| never-nester (max nesting 3) | golangci `nestif` and `gocognit` |
| errors:census | golangci `errorlint`, `wrapcheck` and `nilerr`, matching `CLAUDE.md`'s error rule |
| oxlint | golangci `gocritic`, `misspell`, `revive` (curated rules), `exhaustive`, `contextcheck` |
| (none) | `shellcheck` for `scripts/` and `integration/`, `ruff` for the Python release tools |

- **Baseline, then ratchet.** Existing violations go in a checked-in baseline so the gate blocks
  new ones from day one. Phase 4 burns the baseline down. A baseline entry is never added to
  make a new change pass.
- **Wiring:** `scripts/gates.sh` runs everything; lefthook runs it pre-commit; `ci.yml` gets a
  gates job. `third_party/` is excluded and gets its own drift check (Phase 3).
- **The `check-tNN.sh` scripts** (T16–T25) are audited in Phase 2: fold any that still protect
  behavior into `integration/` or the gates, and delete the rest.
- **Acceptance:** the gate fails on a planted violation of each kind, passes on main, and runs
  in CI. It gets one independent review.

## Phase 2: quality audits

Read-only. Each area gets one Sol run and one Opus run with the `improve` skill, each producing
ranked, self-contained fix plans in `/work/reports/mesh-wave/quality/<area>-<model>.md`.

| Area | Paths |
|---|---|
| CLI and entry | `internal/cli` (`command.go` is the largest file), `cmd/mesh` |
| Daemon | `internal/daemon` (demand, runtime, lifecycle, relay), `internal/procmem` |
| Sessions and terminals | `internal/worker`, `session`, `terminal`, `protocol`, `transport`, `inspection` |
| TUI | `internal/tui` |
| Serving and edge | `internal/edge`, `serve`, `dnsname`, `webauth` |
| Temporary apps | `internal/apps`, `internal/apppill`, `examples/` |
| SSH | `internal/sshd`, `sshfs`, `tunnel` |
| Host setup and updates | `internal/bootstrap`, `identity`, `tailnet`, `update`, `updatebootstrap`, `updategate`, `updateinstall`, `updatenotice`, `release` |
| Recovery, power and state | `internal/recovery`, `agentresume`, `wake`, `wakeclient`, `inhibit`, `storage`, `paths`, `db/` |
| Scripts and release | `scripts/`, `integration/`, `.github/workflows`, goreleaser, Casks |

The coordinator merges both runs into one findings table: area, finding, severity, which models
found it, and fix unit. A finding both models raised ranks first. A finding one model raised is
checked by the coordinator before it becomes a unit.

## Phase 3: security audits

Read-only. The first step is a short threat model (`/work/reports/mesh-wave/security/threat-model.md`):
assets, trust boundaries, attackers (tailnet peer, public internet, local user, compromised
agent, malicious release), and the invariants security depends on. Each surface then gets at
least two Sol runs (different prompts: one attacker-led, one code-led) and one Opus run.

| Surface | What to check |
|---|---|
| **Temporary apps (first)** | Private Tailnet URLs: process isolation from the host and other apps, filesystem reach of app workspaces, owner recognition and browser pairing, name reservation, expiry cleanup and resource limits. The 2026-10-08 removal supersedes public/private switching and live pill injection; probe old sharing paths to prove they stay removed. |
| Private serving; retired public edge | Authentication, request limits, Host handling, TLS, private DNS and serve-on-demand startup. Public serving and VPS-edge tunnels were removed on 2026-10-08; verify obsolete entry points cannot expose content. |
| SSH front door | Auth, sessions over SSH, SFTP/SCP path containment and read-only guarantees, and rejection of retired reverse forwarding |
| Transport | WebSocket auth and resume, replay ring bounds, frame limits, relay backpressure, protocol parsing of hostile frames |
| Local daemon and workers | Socket permissions, cross-user access, attach/steal authorization, signal and kill scope, `meta.json` trust, containment paths |
| Agent hooks and recovery | Hook identity (the 2026-09-25 hijack: inherited `MESH_AGENT_*` env let child processes overwrite saved ids), resume targets, env leakage into child sessions |
| Resource limits | Per-session memory/CPU scopes (the 2026-09-25 OOM killed all of `mesh.service`), hibernation, queue bounds, disk growth of logs and replay |
| Host setup | Auth-key and sudo-password paths, remote output handling, identity verification, installers run as root |
| Updates and supply chain | Release signing and checksum verification in `mesh update` and `install.sh`, GitHub API trust, rollback, pinned actions, govulncheck, `third_party/` (wish, sftp) drift from upstream and patch review |
| Pi wake and power | Target-owned permission, wake protocol spoofing, inhibitor scope |

Findings go in `/work/reports/mesh-wave/security/findings.md` with severity (critical, high,
medium, low), exploit scenario, affected invariant, and fix unit. **Critical and high findings
are fixed before any quality refactor lands in the same area.** A critical finding is reported to
the owner the same turn.

## Phase 4: fixes

- The coordinator turns findings into units, each with a plan: data shape, owning package,
  contracts touched, invariants at risk, acceptance, and the test or integration script that
  fails first.
- Order: critical and high security, then gate baseline burn-down, then quality refactors by
  value, then medium and low security.
- Each unit: an implementer in its own worktree (`/work/worktrees/mesh/<unit>`), one
  independent reviewer (the other model for security fixes), coordinator checks the fixes, merge
  on green CI.
- Large-file refactors (`command.go`, `tui/model.go`, `daemon/demand.go`) are split by
  responsibility, not by line count, and keep behavior identical: existing integration scripts
  are the safety net, plus new ones where coverage is thin.
- Update `02-status.md` and the task briefs as units land, as the pickup rules require.

## Phase 5: release and rollout

- Release through the existing pipeline (`scripts/plan-release.sh`, goreleaser,
  `check-packaging.sh`, Casks).
- Update order: `shaul` (Linux), then `mac`, then this host (`omarchy`), each with
  `mesh update --host`. Before updating this host, keep the previous binary as the rollback and
  confirm live sessions survive (`mesh ls` before and after).
- After each host: `mesh doctor`, sessions attached, serving routes answering, logs clean.

## Phase 6: backlog

- T29 leftovers: production rollout checks and real Safari-device verification of the pill,
  after the temporary-apps security fixes land.
- Agent compatibility work listed in `02-status.md` (other provider versions, a managed
  standalone Codex daemon) stays outside this wave.
- A draft "agent command execution" plan exists only as an uncommitted file in the shared
  `/work/projects/mesh` checkout. It is not part of this wave and needs owner approval first.

## Historical fixture failures

Approved follow-up, 2026-10-08. Plan 336 Track H transfers these reports into this execution home. Reviewed current main `9b7a47cfc05e349e42e816cc72720a1787d138f3` and every issue comment. The existing diagnostics and passing controls are useful evidence; none establishes the causes of these historical failures.

| Report | Retained observation and current evidence | Next bounded action |
|---|---|---|
| [#76](https://github.com/ShaulLavo/mesh/issues/76) | `shell_recovery.sh` and `serve_on_demand.sh` reached worker publication timeout. Original worker evidence was deleted. Six alternating instrumented full suites passed; zsh was unavailable. PR #66 shipped phase/incarnation diagnostics. | On genuine recurrence, retain worker log, metadata, socket, launch marker and process identity before cleanup. Identify the failed publication phase before writing a regression. |
| [#77](https://github.com/ShaulLavo/mesh/issues/77) | A suite-owned worker remained after state deletion and was absent at the next census 149 seconds later. Its creator and exit time are unknown. PR #123 fixed a separately reproduced signal-fixture cleanup leak. | Use fixture ownership receipts to attribute the actual worker and descendants at the next recurrence. Prove cleanup waits for that fixture's processes; preserve unrelated sessions. Do not identify the old PID with the separately fixed fixture. |
| [#78](https://github.com/ShaulLavo/mesh/issues/78) | Profile children received SIGKILL, including later `allocs` / `allocs-close` cases. Attribution stayed unexplained, owned sends empty and available OOM deltas zero. PR #71 added attribution instrumentation; a bounded Go 1.27.0 success control passed. | Retain child incarnation, executable/compiler provenance, owned sends, cgroup and kernel context on recurrence. Unknown sender remains unknown; passing controls and absent OOM counters are not attribution. |
| [#115](https://github.com/ShaulLavo/mesh/issues/115) | `release_transition_checkpoint.sh` reported child-start `fork/exec /bin/sh: operation not permitted` at `2a5056d`. Twelve concurrent controls and a syscall-observed known-good launch passed. PR #142 reports numeric errno and selected child path with `stage=unavailable`. | Preserve the failing child's pre-exec syscall entry/exit sequence on recurrence. Compare setsid, TIOCSCTTY and execve with the known-good control. Sanitize paths/arguments; do not infer the failing syscall from Go's errno. |
| [#194](https://github.com/ShaulLavo/mesh/issues/194) | PR #179 correction run on `503720a` had blank output in the fourth ordinary window, failing `MESH_PROMPT> ` at 4s. A quiet control and three default-concurrency controls passed. | Retain PTY/client startup output and actual worker selection/incarnation before cleanup. Reproduce `integration/helpers/terminal_window.py` fourth-window seam without changing the prompt assertion. |
| [#195](https://github.com/ShaulLavo/mesh/issues/195) | The same run's `temporary_app_server.sh` failed creating an app-setup worker, `workerAlive=false`, `startupLog=child-start-failed` after 5s. Its original worker log was deleted. Three default-concurrency controls passed. | Retain the app-setup worker log and child errno before cleanup, then use the isolated temporary-app fixture. Coordinate diagnostic retention with Fregat Plan 302. Do not blame the unrelated cache change. |
| [#197](https://github.com/ShaulLavo/mesh/issues/197) | Unmodified `a207f0e` control 2 displayed an interrupted-session picker, then missed a fresh prompt at 4s. Output was nonempty, unlike #194. The worker log was removed by normal cleanup. | Preserve relaunch selection, worker identity/startup and PTY receipts at `relaunch_interrupted()` on recurrence. Keep freshness and retained-process identity checks. |
| [#238](https://github.com/ShaulLavo/mesh/issues/238) | `TestAttachConcurrentWriterPrefillsLargePipe` on `ff65d8d` failed `F_SETPIPE_SZ` requesting 128 KiB before attach. Cause demonstrated 2026-12-30: with 128 KiB below `pipe-max-size` and no hard limit, Linux answers `EPERM` only above `pipe-user-pages-soft`, which counts the pipes of all the user's programs. A separate user held above that limit reproduced the failure at the same line 3 of 3 times. | Done. `TestAttachConcurrentWriterStartsWithAFullPipe` compares with the capacity the pipe has and passed 3 of 3 times above the limit. A planted half-empty pipe fails it. |
| [#252](https://github.com/ShaulLavo/mesh/issues/252) | macOS 15 CI cancellation `after_acknowledgement` passed in 120.26s, then the CLI package hit 180s. The one-second post-cancellation assertion passed. Unchanged retry and first merged-main native run passed; that main case took 0.04s. | On recurrence, retain stage timestamps or a native execution trace across setup, stack inspection, cancellation and cleanup. The inspected wake bound was 110s. Preserve cancellation, relay-leak and no-worker-signal assertions. |
| [2026-10-09 recovery fixture](#recovery-races-child-start-failure-2026-10-09) | One local full suite failed the `race-source` worker's child startup on `facabc5`, Go 1.27.2. An isolated run passed with an earlier Go 1.27.1 integration binary and a different temporary path. The child errno was removed by fixture cleanup. | Retain worker evidence, then compare two bounded isolated runs with the same Go 1.27.2 normal binary and different temporary paths. Binary, toolchain, path, and load effects remain unresolved. |
| 2026-10-13 native catalog setup | One local `GOCACHE=/work/cache/mesh-go-build GOMODCACHE=/work/cache/go-mod TMPDIR=/work/tmp go test -race ./...` run with the terminal DNS fix in `5278d25` failed `TestListCatalogRejectsSetupExpiredDuringWakeCacheSettlement/healthy_retained_connection` at `internal/cli/catalog_setup_boundary_test.go:90`: `healthy setup lost native catalog or retained connection set up host cached-fixture: context deadline exceeded`. The healthy case took 1.50s against its 1s setup budget. An isolated race-enabled run on `4eaddff` passed without changing that fixture. This observation is separate from the website URL assertions corrected by that commit. | Run `go test -race -count=1 -run '^TestListCatalogRejectsSetupExpiredDuringWakeCacheSettlement$' ./internal/cli` with JSON output and retain native dial, authentication, host-info, wake-cache settlement, and connection-close timing. Attribute the setup delay before changing its deadline or production behavior. A passing isolated run does not establish the cause. |
| 2026-12-30 two 200 ms limits | One integration run on `b1c89169` failed `application_callers.sh` (`wait --timeout 200ms` answered `state.unavailable`, not `access.denied`) and `window_entry.sh` (the worker did not exit within 200 ms of its stack dump). Eight scripts at once took at most 14 ms and 9 ms for these steps, and 73 ms and 46 ms on one core. What delayed them in that run is unknown. | Neither test is about time, so both steps now have seconds. The failed assertion prints the whole reply and the dump records `waited_ms`. On recurrence, tell the client's deadline from a daemon that waited for `journal.lock` by the message in the reply. |

- [ ] Keep each row as an independent pending investigation. The linked issue bodies/comments retain exact original commands, source hashes and evidence locations. Read them before reproducing; no common cause is established.
- [ ] Establish that observation works on a known-good owned fixture before interpreting a missing event. Retain failure receipts before fixture cleanup, with argument/environment privacy.
- [ ] At a genuine recurrence, attribute the failing operation and add its narrow fail-first regression. Use the approved heavy-job runner and owned state. Do not raise deadlines, weaken assertions, skip cases, change host settings or broadly retry to make a gate green.
- [ ] Do not restart the original broad campaigns merely to close tracker entries. Existing bounded controls reached their stopping points. Native investigations run only on an authorized available host; this closeout makes no Mac execution claim.
- [ ] Record the demonstrated cause, repair and focused verification beside the owning row when it is completed. Until then, issue closure means execution ownership transferred here, never that the bug was fixed or disproved.

### Recovery races child-start failure, 2026-10-09

Approved follow-up. Source: `facabc511852ae66a08bacae2f61dabfe40fd6d6`, the private-app branch later delivered through [PR #285](https://github.com/ShaulLavo/mesh/pull/285). One local `scripts/verify.sh` run failed `integration/recovery_races.sh`; every other integration passed. The suite used Go 1.27.2 and built fresh normal and `mesh_integration` binaries. `recovery_races.sh` received the normal binary. The outer integration deadline was 60s; the reported 5s deadline belongs to worker readiness.

The recorded invocation ran from `/work/worktrees/mesh/disconnect-app-pill`:

```bash
GOCACHE=/work/cache/go-build GOMODCACHE=/work/cache/go/pkg/mod \
GOTMPDIR=/work/tmp/mesh-pill-check/scratch TMPDIR=/work/tmp/mesh-pill-check/scratch \
MISE_DATA_DIR=/work/cache/mise MISE_CACHE_DIR=/work/cache/mise/cache \
MISE_DOWNLOADS_DIR=/work/cache/mise/downloads MESH_INTEGRATION_TIMEOUT=60s \
bun /work/platform-production/heavy/current/run.js --class suite \
  mesh-private-complete-integrations -- scripts/verify.sh
```

The heavy-job receipt in `/work/platform-production/heavy-jobs/2026-10-09.jsonl` ended at `2026-10-09T08:29:12.003Z`, exit 1, after 230038ms. The retained failure was:

```text
FAIL: create failed: {'type': 'error', 'requestId': 'race-source', 'message': 'daemon: session.create: launch worker WE3D: readiness (see /work/tmp/mesh-pill-check/scratch/mesh-recovery-_6s_0goo/remote/s/WE3D/worker.log): worker is still publishing state (elapsed=5.006441284s deadline=2026-10-09T08:28:14.014907002Z phase=launch-marker-present workerPID=1987186 workerAlive=false metaState=unknown startupLog=child-start-failed)'}
```

The immediate isolated control used `MESH=/work/tmp/mesh-pill-check/mesh-integration bash integration/recovery_races.sh` through the suite-class heavy runner. Its receipt, `mesh-recovery-races-recheck`, ended at `2026-10-09T08:31:41.369Z`, exit 0, after 976ms. That executable was an earlier Go 1.27.1 build with the `mesh_integration` tag, and the control used the default temporary path. It does not isolate the full suite's binary, toolchain, temporary path, or concurrency. PR #285's [Go 1.27.2 CI race and full integration checks](https://github.com/ShaulLavo/mesh/actions/runs/37904070707/job/113733182166) also passed. No cause is established by these passing controls.

The fixture removed its temporary directory and worker log. At `integration/helpers/recovery_transactions.py:238`, the exception handler prints terminal and daemon output but omits individual worker logs before cleanup. `internal/worker/memory.go:50` preserves numeric child errno when available; `startupLog=child-start-failed` alone does not retain that errno or identify a failing syscall.

First bounded follow-up:

1. In an isolated checkout, retain `remote/s/*/worker.log`, metadata, launch markers, owned process identity, and fixture startup timestamps before `fixture.close()` and temporary-directory cleanup. Sanitize arguments and environment values. Confirm this capture on a known-good owned fixture.
2. Use source `facabc511852ae66a08bacae2f61dabfe40fd6d6` and the Go 1.27.2 executable at `/work/cache/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.27.2.linux-amd64/bin/go`. Build one normal binary under an owned `/work/tmp` evidence directory through the heavy runner. Record `go version -m` and its SHA-256. Use that same binary for both commands below; do not substitute the older tagged control binary.

   ```bash
   recovery_evidence=$(mktemp -d /work/tmp/mesh-recovery-races-XXXXXX)
   export PATH="/work/cache/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.27.2.linux-amd64/bin:$PATH"
   export GOCACHE=/work/cache/go-build GOMODCACHE=/work/cache/go/pkg/mod
   bun /work/platform-production/heavy/current/run.js --class build \
     recovery-races-control-build -- go build -o "$recovery_evidence/mesh" ./cmd/mesh
   go version -m "$recovery_evidence/mesh"
   sha256sum "$recovery_evidence/mesh"
   ```

3. Run one isolated control for each path, with `GOCACHE=/work/cache/go-build`, `GOMODCACHE=/work/cache/go/pkg/mod`, and the pinned Go toolchain on `PATH`:

   ```bash
   mkdir -p /work/tmp/mesh-pill-check/scratch
   TMPDIR=/work/tmp/mesh-pill-check/scratch GOTMPDIR=/work/tmp/mesh-pill-check/scratch \
   MESH="$recovery_evidence/mesh" bun /work/platform-production/heavy/current/run.js \
     --class suite recovery-races-same-path -- timeout 60s bash integration/recovery_races.sh
   TMPDIR=/tmp GOTMPDIR=/work/tmp/mesh-pill-check/scratch \
   MESH="$recovery_evidence/mesh" bun /work/platform-production/heavy/current/run.js \
     --class suite recovery-races-short-path -- timeout 60s bash integration/recovery_races.sh
   ```

4. On recurrence, read the retained child-start errno and path first. Distinguish child launch failure from a worker that remains alive but cannot publish metadata or a socket. Use the owned process and resource receipts to assess load, process limits, and path effects. Attribute a pre-exec syscall only with a retained syscall trace. Neither the source path nor the load is a demonstrated cause yet.

Update, 2026-12-30: `integration/window_entry.sh` failed once in 48 runs with the same `launch worker …: readiness` prefix. The worker had joined its systemd scope and the fixture ended about 1.2 seconds later, so the worker ended early instead of using up the 30-second wait. The rest of the message was lost, so it is not established that this is the same failure. Both fixtures start `window_shell.sh`. Another 60 starts, four side by side with two busy loops on one core, all passed. Step 1 is partly done: a failing recovery fixture now prints every worker log, including an empty one, and names each session that never published. On recurrence, read the errno there: `ETXTBSY` points at the command's file, `EPERM` or `EIO` at the controlling terminal and `EAGAIN` at a process limit. An empty log means that the worker ended without reporting an error, for example because it was killed.

Keep this item open until a bounded reproduction establishes the cause and a focused regression proves its repair. Preserve readiness and recovery assertions and their deadlines. No new issue or broad reproduction campaign is required for this recorded follow-up.

## Local verification follow-up, 2026-10-10

Status: Approved. Found while verifying temporary-app size limits in
[PR #294](https://github.com/ShaulLavo/mesh/pull/294), source `30eceb5`, based on
`7a77d1a`. Go 1.27.2, Linux. Retained output is under
`/work/reports/mesh-app-size-20261010/`.

The app-specific race checks and the real-daemon 65 MiB create/update/restart/serve/
download integration passed. The full quality gates passed. The full race suite
and integration suite reported these separate failures in unchanged paths:

- `TestCheckedApprovalRestrictedKeysAndConcurrentWriters` failed twice, in the
  full race suite and a bounded isolated rerun, at
  `internal/cli/device_approval_test.go:328` with
  `identity: grants writer contention exceeded 250ms: resource temporarily unavailable`.
  The test launches four approval writers. Inspect the lock deadline in
  `internal/identity/grants.go:181` and measure lock hold time during policy
  publication before choosing a repair. Preserve the bounded lock and
  restricted-key assertions.
- `integration/temporary_app_update.sh` failed three runs that reached recovery,
  including an isolated 60-second rerun, at line 160 with
  `FAIL: recovery left the interrupted setup worker running`.
  Inspect `internal/apps/origin.go:1345`, `resolveCandidate`, and its worker-stop
  adapter. The fixture removes logs and worker metadata on exit. On the next
  reproduction retain the setup PID, `/proc/<pid>/stat`, candidate workspace count,
  and origin/worker logs before cleanup. Establish whether the worker is running,
  blocked or a zombie before changing recovery or the assertion.
- The full CLI race package reached its 10-minute package deadline while
  `TestUpdateFlowRemoteAuthorizationIsNotFailure` had just started. Its stack
  was in `os.File.Sync` called by `internal/identity/identity.go:91`.
  `TestIssuerBoundsNeverCompletingACMEOrder` exceeded its one-second assertion
  by 24 ms. `TestHelperRecoveryRollbackDeadlineKeepsGenuineReceipt` reported
  `start helper build probe: context deadline exceeded; started=false`.
  Those three targeted tests passed in the isolated rerun. Concurrent workload
  and storage timing are possibilities, not established causes. Do not widen
  production or fixture deadlines without measuring the affected path.

Verification on source `bfa4697`, Go 1.27.2, Linux, repeated the approval writer
failure once at `internal/cli/device_approval_test.go:328`. The command was
`TMPDIR=/work/tmp/mesh-ci-20261010 GOCACHE=/work/cache/go-build GOTMPDIR=/work/tmp/mesh-ci-20261010/go-tmp go test -race -count=1 -timeout=10m -json ./internal/cli`.
It finished in 434.245s. Output is retained in
`/work/reports/mesh-ci-20261010/cli-local-retry.jsonl`. The same run exposed an
attachment fixture cleanup race after `attachment did not start`: cleanup closed
the input while the command read its file descriptor in
`internal/cli/update_notice.go:68`. The fixture now cancels and waits for its
command before closing files. Ten focused race runs and a forced early setup
failure control verified the cleanup. The approval fixture also waits for all four
writers before cleanup when one reports an error. The approval writer follow-up
remains open; its production lock deadline is unchanged.

Run the narrow reproductions from the source checkout, with a short scratch root
on the workload SSD:

```sh
mkdir -p /work/tmp/mesh-verification-followup
TMPDIR=/work/tmp/mesh-verification-followup MESH_SHORT_TMP=/work/tmp/mesh-verification-followup \
go test -race -count=1 -timeout=180s ./internal/cli \
  -run '^TestCheckedApprovalRestrictedKeysAndConcurrentWriters$'
go build -tags mesh_integration -o /work/tmp/mesh-verification-followup/mesh ./cmd/mesh
TMPDIR=/work/tmp/mesh-verification-followup MESH_SHORT_TMP=/work/tmp/mesh-verification-followup \
MESH_INTEGRATION_BINARY=/work/tmp/mesh-verification-followup/mesh \
timeout 60s bash integration/temporary_app_update.sh
```

The same full integration run exposed a separate benchmark fixture race:
its cancellation signal interrupted `timer.start()` before the exception handler
was active. [PR #295](https://github.com/ShaulLavo/mesh/pull/295) moves that call
inside the existing handler. The complete benchmark harness integration passed
with the repair, including cancellation cleanup. No new issue was opened.

## App worker ownership follow-up, 2026-11-01

Status: Approved bounded repair. The historical interrupted-setup cause above remains unconfirmed.
[Audit 002's proof and ownership design](../audit/app-worker-ownership.md) records a separate conditional reproduction. A failed create returned a live worker ID plus a publication error, label discovery succeeded empty, and rollback deleted its workspace. The unchanged proof and a marked Stop-before-delete companion now exercise both fail-closed retention and successful cleanup. Once a setup claim is durably saved, recovery can stop that exact incarnation even when discovery misses it. The old integration kill can precede that save, so this repair does not establish the historical cause.

App reservations now retain the complete app label and an immutable random token until verified completion is saved. Unknown exit or identity keeps the app's files and reports an error naming the unresolved returned worker ID. Operators may see owner-marked session directories, `.launching` reservations, or deferred physical deletion after offline `mesh rm` recorded `.forgotten`. Offline removal still succeeds. Online physical removal waits for app release. Catalog absence is not evidence that a command ended. A marker alone proves neither liveness nor safe removal.

The accepted launch-before-save gap remains. A crash can leave pins for several affected attempts, with no small bound on retained log or recovery bytes. An invisible pre-save command can remain live or lose its workspace. Do not rerun a recipe while ownership is unresolved or delete its marker without exact end and quiescence proof. A stronger pre-launch recovery design is outside this repair.

## Local gate diagnosis follow-up, 2026-11-01

Status: Approved follow-up, separate from app ownership. Evidence against `c47b35ce8a6e6e309bec9b99064230873ed86e69`, Go 1.27.3 on the PC, is in `/work/reports/wave-20261101/mesh-audit/gate-diagnosis/DIAGNOSIS.md`.

- Enrollment recurrence is attributed to the durable-publication queue. Concurrent focused harnesses failed 10 of 20 enrollments. Sixteen serialized publications exhausted the existing 1.5-second acquisition budget. Runtime profiles recorded 25.37 seconds in fsync during the 28.159-second package, against 40.562 ms aggregate scheduling delay. There is no demonstrated lock-order cycle. Own the repair in `internal/fleetshare/{files,store}.go` with a deterministic publication-queue regression. Preserve bounds, atomic publication, durability, and cross-process exclusion. The cause of elevated fsync latency is not identified.
- Catalog SQLITE_BUSY reproduced in 2 of 20 concurrent focused cases. All four tested connections passed the 150 ms advisory and 5000 ms authoritative busy checks. Parent holder-release markers arrived 51.30 and 51.43 ms after writers started. The exact child lock holder remains unresolved. Trace existing helpers through rollback, Save, and Close before changing storage or advisory behavior. Preserve the 150 ms SQLite and 200 ms caller budgets. No retry or timeout widening is justified.
- ACME passed 20 of 20 concurrent controls. The historical 1.325233605-second failure remains unresolved beside the October 10 evidence. Whole-Renew timing includes context-insensitive durable key and account setup before fake AuthorizeOrder. Passing traces measure fsync as dominant, not a provider stall. Capture the failing stage before changing production or the assertion.

The serial controls passed. These observations do not share a proved cause. No unrelated fleetshare, CLI, DNS source, or baseline exception is part of audit 002. Public exact-head CI is a separate gate and does not erase these local findings.


## CI performance gate follow-up, 2026-11-04

Status: Race-overlap reduction dropped under its critical-path stop condition.
Keep full Linux, native ARM and macOS, and long or symlinked socket coverage.
The exact duplicate AMD64 naming run saves runner time if narrowed, but does
not shorten CI's critical path. No race reduction was made.

Read-only timing evidence from CI runs
[41808710848](https://github.com/ShaulLavo/mesh/actions/runs/41808710848),
[41308304304](https://github.com/ShaulLavo/mesh/actions/runs/41308304304), and
[41314115511](https://github.com/ShaulLavo/mesh/actions/runs/41314115511)
puts the serial race-and-integration job at 630 to 749 seconds, versus about
350 seconds for the next largest job. The CLI package alone took 207 to 235
seconds. The old 150-second package baseline therefore cannot identify a slow
individual test. Preserve assertions and production deadlines; a future timing
check must use a package budget that admits the complete measured workload.

Approved follow-up, scheduled later: assess running integrations independently
of the race step in `.github/workflows/ci.yml`. First prove which build and
cache artifacts `scripts/verify.sh` needs and measure the candidate on our own
machines. Preserve every blocking check and native-path assertion. The observed
job times identify the bottleneck, not guaranteed savings from a new shape.

The bounded local gate also exposed a test-only nested socket-root assumption.
`internal/testenv/socket_test.go` now reserves its nested fixture root under
canonical `/tmp`; runtime path selection and the 103-byte limit are unchanged.
The before-fix 40-byte TMPDIR failed both assertions, and the repaired fixtures
pass normal, middle-length, long and symlinked root cases with and without a
short override.

## Hosted smoke cleanup expiry, November 7, 2026

- [ ] Revisit on genuine recurrence. [PR 382's hosted integration job](https://github.com/ShaulLavo/mesh/actions/runs/42322921979/job/128251455988) tested merge `22f63a12ef2902d8c69bc7461d043cf9a1d8eae0`. The real 60-second integration-owner budget expired during cleanup of the final two-session smoke case in `integration/bench_harness.sh`, not during its 14 unit tests, which passed in 0.440 seconds. The smoke actor signaled its second daemon at 01:42:13.653501 UTC; the integration owner committed to timeout status 124 at 01:42:15.218746 UTC. The actor later reported both sessions measured and cleaned. The shell's following JSON assertions are not proven to have executed in that failed run.
- Two bounded controls through the actual verifier passed on current main `c3f2a910` and the exact failed merge. Both retained the 60-second owner budget, original nested deadlines, full smoke assertions and teardown. The changed shared port owner creates no reservations for this entry. These warm-PC controls do not recreate hosted concurrency or identify the original wait. Evidence and the rerunnable `focused.py` are in `execution/001/bench-harness-timeout` under the November 6 Mesh audit report.
- The independent source review has no findings. Managing accepted non-reproduction under the same rule as PRs 357 and 373. No timeout increase, workload reduction, speculative patch or further capture is commissioned. Require a normal green run on reviewed source before merge. If the expiry recurs, retain phase timings from build, workload and cleanup, owner event timestamps, concurrent jobs, and the actual blocked operation before choosing a repair.

## Hosted-runner timing cluster

- [ ] On genuine recurrence, compare the three timing-sensitive observations together before treating them as unrelated product failures: PR 373's passing 120.19-second cancellation subtest and 300-second package expiry, PR 357's `SQLITE_BUSY` around the 150 ms SQLite and 200 ms caller bounds, and PR 382's final smoke cleanup expiry under its 60-second owner budget. The first is recorded in [session boundaries](11-session-contract-and-boundaries.md); the catalog [failed job](https://github.com/ShaulLavo/mesh/actions/runs/42308346876/job/128203547693) and [non-reproducing hosted capture](https://github.com/ShaulLavo/mesh/actions/runs/42317710502/job/128234344868) preserve its evidence; the smoke record above links its failed job and both bounded controls.
- Slow hosted filesystem barriers, disk contention and CPU starvation against tight internal budgets are hypotheses, not established causes. Compare actual hosted OS/toolchain, runner load, sibling jobs, build/cache state, time inside transaction/barrier/cleanup phases and scheduler waits. Distinguish a legitimate product operation exceeding its budget from a fixture or runner delay. Preserve the current bounds and assertions while collecting evidence; none of these non-reproducing cases justifies a broad retry campaign or a deadline change.

The catalog member of this historical cluster has a confirmed product disposition.
PR 398 merged at `a8bec4a9cd640fe176fcc9999a9d094f93b708be` with the approved
advisory writer contract recorded below. Its normal required checks and actual
main CI passed. PR 382's later Linux and macOS writer failures are genuine BUSY
recurrences covered by that repair, not additional timing non-reproductions.
The old 150 ms and 200 ms write bounds remain historical observations, not the
current cache-write contract. The smoke cleanup non-reproduction above and
PR 373's separate disposition remain unchanged. The original hosted lock holder,
filesystem delay, and suggested shared runner causes remain unproved.

## Done when

- Gates run in pre-commit and CI; the baseline is empty or every remaining entry has a reason.
- Every area has two quality reports and every surface has at least three security reports,
  all merged into the findings tables.
- Every critical and high finding is fixed with a test that fails without the fix; the rest are
  fixed or parked with a reason in the findings table.
- Main CI green, released, all three hosts updated, and the handoff lists what was parked.


### Catalog writer BUSY observation, November 7, 2026

- [ ] Revisit only on genuine recurrence. [Hosted race job 128203547693](https://github.com/ShaulLavo/mesh/actions/runs/42308346876/job/128203547693) at source `7512634b4f416045d00b2929db1096cfff4d1757` failed `TestCatalogCacheConcurrentWriters` in writer-1's `ReconcileHost` / `UpsertHost` with `SQLITE_BUSY` after about 0.19 seconds. Preserve the advisory SQLite timeout of 150 ms and caller context of 200 ms when comparing a recurrence.
- Two bounded local diagnosis rounds, including five focused race repetitions and owning suites, did not reproduce this exact hosted failure. All 24 checked pooled and reopened connections had the intended driver settings. A deliberate sustained-holder control proves the existing bounded BUSY path, not the historical cause. Earlier separately recorded contention evidence above remains unchanged.
- The one authorized [hosted writer capture](https://github.com/ShaulLavo/mesh/actions/runs/42317710502/job/128234344868) passed the full Go race suite, with `internal/cli` passing in 303.499 seconds. Successful package output suppressed helper traces, so this run supplies no hosted lock-duration measurement and supports no timeout or critical-section change. Its unrelated `serve_kept.sh` failure reports a listener port collision and has a separate repair owner.
- Managing accepted non-reproduction and unblocked ordinary source acceptance. The diagnostic-only delta was removed before fresh required CI. No more captures or broad retries are authorized for this observation. On recurrence, preserve both writer traces through Save, rollback and Close, distinguish observed lock-held lower bounds from return-time upper bounds, and decide whether a real disk transaction exceeds the product budget before changing the test or product. Evidence is retained under `execution/007/pr4/cache-facts/host-composition/catalog-writer-correction` and `catalog-writer-hosted-capture` in the November 6 Mesh audit report.

#### Approved advisory writer contract, November 7, 2026

The owner now authorizes a product repair. This decision supersedes the old
150 ms SQLite and 200 ms cache-write promises above, but preserves their failed
runs and diagnosis. Recurrence is confirmed in Linux and macOS PR 382 jobs
[128274750586](https://github.com/ShaulLavo/mesh/actions/runs/42330204565/job/128274750586)
and [128274786619](https://github.com/ShaulLavo/mesh/actions/runs/42330204565/job/128274786619),
Cask dispatch job
[128270836794](https://github.com/ShaulLavo/mesh/actions/runs/42328974031/job/128270836794),
and main's Linux job
[128298590879](https://github.com/ShaulLavo/mesh/actions/runs/42337793749/job/128298590879).
Each fails the concurrent catalog writer at Save, ReconcileHost, UpsertHost.
The exact historical lock holder and filesystem delay remain unproved.

The catalog is advisory. A busy cache writer must not fail a live observation.
Advisory runtime connections retain WAL and select `BEGIN IMMEDIATE` through
modernc's `_txlock` option. Validation, serialization and parameter preparation
stay outside the write transaction. Host, sessions and facts, or host and services,
still commit or roll back together. Authoritative storage keeps its existing
5000 ms handler and fatal error behavior. Migration opens keep their fail-fast
contract and are not given a longer budget.

The advisory writer admission budget is 5 seconds. SQLite's native busy handler
can outlast context cancellation, so admission uses native waits of at most
100 ms, clipped to the remaining budget and caller deadline. Waiting for a pool slot, new connection
setup and `BEGIN` share that one admission budget. Pool exhaustion also skips
only before a transaction begins and while the enclosing caller remains live. Only admission is retried, never
a statement or transaction body. Connections start with a 150 ms native reader
wait, which is restored after commit, rollback or failed admission. A failed reset
discards that connection. This keeps new reader initialization within its short
budget instead of inheriting the writer's five seconds. `SQLITE_BUSY` at exhausted
admission is marked only for advisory stores. `SQLiteCatalogCache` logs the skipped
host and operation and returns `persisted=false` with no caller error while its
context remains live. A confirmed commit returns `persisted=true`. Cancellation, invalid
data, corruption, other SQLite errors and failures after admission remain errors.

Human and picker session and service cache-write caps are 6 seconds. Existing
outer query, command and picker deadlines still take precedence. Agent session
saves use the command's remaining timeout. Cache reads retain their 200 ms cap.
`CollectHostSessions`, `pickerState.saveCache`, `loadAgentRemoteSessions`,
`CollectServiceCatalog` and its agent adapter, both picker service writers, and
the post-delete service-cache update use this same advisory boundary. No daemon
write is converted into advisory success. Memoizing callers update their saved
snapshot only after a confirmed commit, so an identical later observation can repair
a skipped write. Live picker publication never waits for persistence. Each active
watch owns one joined cache writer and at most one pending immutable snapshot;
a newer snapshot replaces the pending one. Watch cancellation cancels and joins
that writer before the watch ends. There is no detached persistence queue or work
that outlives its watch. Cache errors remain visible without hiding live rows.

Permanent controls replace the old concurrent success timing promise with no
caller-visible BUSY, valid rows, integrity checks and convergence after contention.
A held real writer exhausts the full budget through the human and service catalog
collectors and the agent session command. They preserve live authority and the
previous complete cached rows and facts. Additional controls retain short-deadline
and parent cancellation, immediate admission, pool settings, rollback on a real
constraint error, invalid-input rejection, corruption errors and authoritative
failure. Red and green evidence and the complete caller inventory are in
`/work/reports/wave-20261106/audits2/mesh/execution/007/pr4/cache-facts/host-composition/advisory-write-contract/REPORT.md`.
No further hosted capture or repetition campaign is part of this repair.

Parent review corrections retain deterministic controls for skipped-write session
and service convergence, live session and service publication during contention,
reader connection deadlines, writer connection admission, coalescing and joining,
and asynchronous cache error visibility. The cache-write result is migrated through
all real callers and fixtures, without preserving an error-only compatibility API.


### Native CLI package alarm, November 7, 2026

The native macOS job [128410191679](https://github.com/ShaulLavo/mesh/actions/runs/42374820906/job/128410191679) hit Go's 300-second package alarm after 659 successful top-level CLI tests. The running wake test had taken less than one second. No individual test failure was reported. The complete unchanged CLI race package at the same source passed on Linux in 310.092 seconds, with 679 tests passing and its child-process fixture skipped normally. The 100 cold migration rounds and intentional admission-budget controls remain required coverage.

The supported harness candidate is a 350-second package alarm, 12.87 percent above that complete Linux observation. This is not a measurement or guarantee of native macOS completion. Independent review and a normal green native run must validate the candidate. All six packages, both native runners, long and symlinked scratch, helper checks, uploads and the 10-minute job ceiling remain unchanged. Product and caller deadlines, assertions, repetitions, filters and baselines are not relaxed. The prior failed run remains historical evidence.


### Fleet fixture port ownership, November 7, 2026

Main source ad8ad3ac failed integration job 128441692746 in run 42385431420. `fleet_sharing.sh` could not bind its upcloud-2 fixture at 127.0.0.1:49889 because the address was already in use. Race tests and every other integration passed. This is a concrete released-port defect, not the catalog BUSY failure or an assumed timing flake.

The shared fleet Device selected a port and immediately closed its socket before constructing all devices and starting their daemons. A deterministic regression now attempts competing binds before startup and between listener restarts, then requires the port to be reusable after fixture cleanup. It fails on the old helper. The fixture now retains a non-listening dual-stack socket until its own daemon and workers finish cleanup. Actual consumers are fleet sharing, fleet profiles, and automatic-update fixtures. No production code, timeout, retry, or assertion is relaxed. Source review and ordinary current-head CI remain delivery gates.

### Window-entry cleanup acknowledgment, November 7, 2026

- [ ] Revisit only on genuine recurrence. PR 406's normal integration job
  [128508154961](https://github.com/ShaulLavo/mesh/actions/runs/42407465468/job/128508154961)
  failed `window_entry.sh` during teardown with PR head
  `85a94cfccf93cd5200d544c26ea3f5260a21a79f`, checked out as synthetic merge
  `4b6bfad4e39c73bf9ca745a35b4b84ff802c2ff9`. One private generic worker did
  not answer its kill before the fixture deadline. Its worker and interactive
  Bash remained until the integration owner killed them. The log does not
  identify the blocked worker operation or establish why the deadline expired.
- Two selected-verifier attempts at that exact PR head passed on Linux with
  four configured concurrent slots and the unchanged 60-second CI entry budget.
  The first selected `window_entry.sh` alone. The second selected it alongside
  `fixture_cleanup.sh`, `kill_waits.sh`, and `session_control.sh`; all four passed.
  The 25-second scenario alarm, 25-second total fixture cleanup allowance,
  10-second kill exchange, and product deadlines were unchanged. These bounded
  controls did not repeat the complete hosted suite or establish its cause.
- Source inspection and focused worker lifecycle race controls found no
  demonstrated defect. No product, fixture, diagnostic, retry, timeout, workflow,
  assertion, or baseline change follows from this non-reproduction. Normal green
  CI on reviewed source remains required. Preserve the hosted failure and the
  bounded controls in
  `/work/reports/wave-20261106/audits2/mesh/execution/008/u2/main410-integration/window-entry-failure/REPORT.md`.


### Current main delivery failures, November 7, 2026

Main run 42398014971 at `bcadc17d039fc09b3499c02fa3d0c87a57520a02`
failed only `control_authentication.sh` in integration job 128479476957.
`Fixture.start_remote` reached `device approve --allow-root -- ID`, which exited
1 at `terminal_window.py:408`. Its captured stderr was not printed, and the job
uploaded no integration-state artifact. The complete job log provides no more
specific error. This remains unexplained, not a proven lock or readiness bug.

Two focused controls at merged main `79e655a7566bb8249e34d20c5cfffce5bb679f45`
passed under the unchanged integration owner and its original 60-second CI
budget. Review of the fixture environment, approval arguments, grant publisher,
and bounded writer locks found no proven correction. No product or fixture
changes, deadline widening, extra capture, or third attempt were made for this
failure. Keep the historical failure and require a normal green run on reviewed
source before merge. The same main commit already passed the normal integration
job 128479855811 in run 42398138089, but its release proof failed separately.

All three native release-proof jobs in run 42398138089 failed on the retained
v0.1.296 worker probe after the older retained releases passed. The old fixture
invoked the hidden worker command without a reservation. The checksum-verified
published Linux amd64 binary reproduces the three-second socket failure and
rejects that exact command with `invalid reservation instance`. The fixture now
asks the retained daemon to create its own worker through `session.create`,
without private launch flags or version branches. The original digest, version,
protocol, process liveness, and unchanged-metadata checks remain. Socket and
request stages stay bounded at three seconds. Focused race controls pass with
published v0.1.295 and v0.1.296. Independent review and ordinary native CI remain
required. Evidence is under
`/work/reports/wave-20261106/audits2/mesh/execution/delivery/resume-20261107/main-current-failures/`.
