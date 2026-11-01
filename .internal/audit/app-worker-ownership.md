# App worker ownership reproduction and design

Status: Approved reproduction stage, completed November 1, 2026. Production repair is not authorized by this note.

Design status: Pending independent Sol review. The design below was written on November 1, 2026 by Claude Opus 5.5 (`claude-opus-5-5`) as the Mesh audit 002 design task (coordinator task `9e3a88f4-55de-4b56-a819-579842bb1cd5`). No independent review has happened yet. The coordinator owns that gate and the later implementation handoff. Nothing here authorizes a production edit.

Design source: `origin/main` at `c47b35ce8a6e6e309bec9b99064230873ed86e69`, with immutable proof commit `4c0121d9dbfed459724ce014494340e92798b8c3` imported unchanged as the design branch's parent. The design lane is `/home/shaul/.t3/worktrees/mesh/t3-ce0456b1`, branch `t3/audit-002-app-worker-design`. Design evidence is in `/work/reports/wave-20261101/mesh-audit/002-design/`.

## Source and scope

Execution base and audited source are `c47b35ce8a6e6e309bec9b99064230873ed86e69`. The supplied clean lane was fetched and based on current `origin/main` before edits. Both exact Plan 002 drift guards were empty before edits. The fixture, recovery-test, and module dependency comparison was also empty.

Worktree is `/home/shaul/.t3/worktrees/mesh/t3-8ce33594`. Branch is `t3/audit-002-worker-ownership-repro`. Only these repository paths change:

- `internal/apps/origin_worker_ownership_test.go`.
- `internal/daemon/apps_ownership_test.go`.
- `.internal/audit/app-worker-ownership.md`.

All production code, Plan 07, dependencies, versions, baselines, and live Mesh state remain unchanged. Plan 003 owns `internal/apps/origin.go`. This intentionally failing proof stays in a local commit. It must not be pushed or merged before the reviewed repair makes it green.

## What the runtime proves

`TestAppPostLaunchFailureStopsKnownWorker` calls the real `Origin.Handle` with a static create, uploaded fixture source, and a setup recipe. The path reaches `create`, `runSetup`, `start`, `failCreate`, and `cleanup`. No shell or server runs.

The worker fixture keeps liveness independent of label discovery. `Start` sees the extracted `index.html`, records synthetic worker `7K3D` as alive, and returns that ID with a sentinel publication error. `Find` succeeds with no match for both app labels. Only `Stop` addressed to the exact ID can remove that synthetic worker during the operation.

The actual operation returns the wrapped sentinel error. Rollback makes both successful empty label lookups and makes no direct stop. Worker `7K3D` remains alive while its previously observed workspace file is absent. The expected safety assertion fails. Fixture cleanup then clears its own synthetic worker and verifies that the origin has no operation gates left.

The result agrees with the source trace. `Origin.start` at `internal/apps/origin.go:504-511` returns an empty ID on error. `runSetup` at `:1148-1155` returns before recording a session. `failCreate` at `:1325-1328` calls cleanup. `stopLabel` at `:1486-1497` treats successful empty discovery as success, and cleanup at `:1499-1523` removes app files.

`TestAppWorkersPreservePostLaunchIdentity` calls the actual daemon adapter and lifecycle. Its test-local equivalent of `unpublishedLifecycle` uses an empty catalog with a sentinel reconciliation failure. Its launched worker is a synthetic Unix-socket fixture with running metadata, not a real process. The adapter returns exact ID `7K3D` and a `publicationError` wrapping the sentinel. `Find` succeeds empty while `sessionExit` still reports no exit. Direct `Stop` sends `protocol.TypeKill` through the production `connectOwned` path and leaves exit metadata.

The adapter fixture has a five-second accept deadline, a three-second connection deadline, and a five-second cleanup join. Closing the listener and joining the combined accept/handler goroutine is explicit. `Origin.Close` is not used as worker teardown.

## Commands and retained evidence

Evidence is under `/work/reports/wave-20261101/mesh-audit/002-reproduction/`. `run.sh` records exact commands, exit statuses, resource ownership, host census, and cleanup receipts. The PC heavy runner admitted the suite with no wait. No Boat upload or provider call was needed. Go was `go1.27.3 linux/amd64`.

All Go commands use the mise shim PATH, `GOFLAGS=-mod=readonly`, `GOTOOLCHAIN=local`, `GOPROXY=off`, and `GOSUMDB=off`. Existing Go caches are on `/work/cache`. Scratch, fixture files, build temporary files, and short sockets are under one owned `/work/tmp/m002-*` directory. Outer process deadlines supplement the unchanged package deadlines.

| Command | Outcome |
| --- | --- |
| `go test -race -count=1 -timeout=60s ./internal/apps -run '^TestAppPostLaunchFailureStopsKnownWorker$'` | Expected exit 1. `rollback deleted the workspace while known post-launch worker 7K3D remained alive; empty catalog discovery did not establish exit`. No unrelated setup or storage failure. |
| `go test -race -count=1 -timeout=60s -v ./internal/daemon -run '^TestAppWorkersPreservePostLaunchIdentity$'` | Exit 0. ID plus error, successful empty discovery while running, exact-ID kill, exit metadata, and joined fixture goroutine. |
| `go test -race -count=1 -timeout=180s ./internal/daemon -run '^Test(Labelled\|OwnedStop\|DemandStopsAnUnpublished)'` | Exit 0. Existing lifecycle contracts remain green. |
| `go test -race -count=1 -timeout=180s ./internal/apps -run '^Test(CandidateRollbackWaitsForStorage\|CleanupWaitsForStorageWhenRootStillExists\|RetiredUploadIsNotRevivedByItsWriter)$'` | Exit 0. Existing app storage and operation guards remain green. |
| `git diff --check` and exact three-path scope check | Pass. No production dependency changes. |

The pipe characters in the table are Markdown-escaped. The `.command` files contain the executable arguments without table escaping. No broad suite, integration campaign, release, or baseline update ran. The normal commit hook invokes scoped `scripts/gates.sh --fast`. Its first attempt found ten new test-only lint findings. The fixture now uses a confined source root and wraps its socket errors. No baseline changed.

## Observed transitions

This table records current behavior. It does not select a repair structure.

| Point | Identity and evidence | Current result |
| --- | --- | --- |
| Uploaded source becomes setup workspace | Extracted source is present when fixture `Start` runs. | Setup is reached through the real create path. |
| Worker start returns | `7K3D` is alive in the fixture and accompanies the sentinel error. | `Origin.start` returns an empty ID with the wrapped error. |
| Setup unwinds | Error returns before successful-session bookkeeping. | `failCreate` starts rollback. |
| Cleanup discovers labels | Both `Find` calls succeed with no match. | No `Stop` call occurs. |
| Cleanup removes workspace | Worker liveness is unchanged. | Previously present source file is gone. |
| Adapter receives direct stop | Catalog remains empty, but exact ID addresses the Unix socket. | Kill is received and exited metadata is recorded. |
| Test teardown | Synthetic fixture state, listener, connection, goroutine, and scratch are owned by this run. | All are released. |

## Crash-point limits

These are source-derived limits for the design handoff, not crash tests or an approved durability design.

| Crash point | What this proof establishes | Still unproved |
| --- | --- | --- |
| Before worker start | No worker was launched by this fixture yet. | General crash recovery is outside this reproduction. |
| After worker start returns ID plus error | The caller has a possibly live exact ID. The app helper discards it. | How ownership survives a crash or failed save. |
| After the helper returns the error | Successful-session bookkeeping has not run. | Restart recovery of this failed attempt. |
| After empty discovery, before deletion | Empty catalog discovery coexists with a running fixture worker. | A safe persistence and stop order under every interruption. |
| After workspace deletion | This run still observes the synthetic worker alive. | Historical process state, frequency, and deployed impact. |
| After direct stop | This fixture receives kill and records exit. | Crash behavior between stop, ownership-clear save, and file removal. |

## Plan 07 disposition

The existing `.internal/plan/07-quality-and-security-wave.md:256-263` observation stays open and unconfirmed. It concerns a real setup worker left after interrupted-update recovery. The original logs and worker metadata were removed. The requested PID, `/proc/<pid>/stat`, candidate counts, and origin/worker logs cannot be recovered from this test.

The new proof concerns failed static create after ID-plus-publication-error, successful empty catalog discovery, and synthetic liveness. It reaches the same setup-stop boundary but does not reproduce interrupted update, restart, or a real running, blocked, or zombie process. It neither establishes nor rules out a common cause. Attach this proof to the existing investigation during design. Do not close or rewrite Plan 07 from this result. No duplicate investigation or issue was opened.

### Design-stage disposition

The Plan 07 item stays open, and its historical cause stays unconfirmed. This design adds one source fact and one consequence, nothing more.

The source fact is that the Plan 07 path does not cross the proven 002 defect. In `integration/temporary_app_update.sh:143-168` the setup worker started successfully (the fixture reads its PID from `meta.json`), so `runSetup` already saved `Candidate.Session` at `origin.go:1152-1157`. But `resolveCandidate` at `:1371-1402` never reads `Candidate.Session`. It stops by label only, so after a restart it depends on `findLabelled` seeing the worker. The comment at `:1141-1142` says the session is recorded "so a crash leaves it findable", and nothing consumes it.

The consequence is that the repair below makes candidate rollback stop the setup worker by its exact recorded ID before any label lookup. That removes one possible cause of the Plan 07 symptom, catalog discovery missing the setup worker at recovery time. It does not address other possibilities. Examples are a first maintenance pass that has not finished inside the script's 10-second poll, the stop budget, or the running, blocked, and zombie states the item asks to tell apart. This note does not rank them. The implementation PR links this note from the Plan 07 item and leaves the item open. If `integration/temporary_app_update.sh` passes in the implementation's `./scripts/verify.sh` runs, record that as one more data point, not as a cause. The next failing run still needs the PID, `/proc/<pid>/stat`, candidate count, and logs the item asks for. No new broad recovery investigation is assigned.

## Design

This section is the implementation design Plan 002 asks for. It is pending independent review.

### Decisions in brief

1. The origin records every worker ID that `Workers.Start` returns, with or without an error, in a small per-app list kept in `originState` beside `Apps`, not inside `localApp`. It saves that list before `start` returns, using a context that survives caller cancellation.
2. An entry leaves the list only when the lifecycle has verified the worker ended. That means `Workers.Stop(ctx, id)` returned nil for that exact ID, or `Wait` returned that worker's exit status.
3. Every stop of an app label first stops the exact recorded IDs for that label, then does today's label lookup. A successful empty lookup is accepted only for workers with no recorded ID. Catalog absence never clears a recorded ID.
4. `start` refuses to launch under a label while any recorded ID for that label is still unresolved. It first tries to stop those IDs. That one rule covers failed updates, restored records, restart recovery, and revoked operations.
5. Cleanup and candidate rollback keep their current order. Cleanup withdraws access, stops workers, removes files, then deletes the record and saves. Candidate rollback saves the restored record, stops workers, removes the candidate workspace, then clears `Candidate`. A verified stop clears its entry in memory, and the sequence's next save makes that durable. `Workers.Forget` moves after the final save, because it deletes ended session directories, and a recorded ID must never outlive the directory that proves its worker ended.
6. The daemon's `appWorkers.Stop` refuses to kill a session whose recorded label is not an app worker label. Session IDs are four random characters and come back once the catalog retires a directory, so a durable ID must not be able to reach an ordinary session.

Each decision is backed by an existing in-tree rule. The demand route already keeps a launched session as `ownsUncertain` until it is seen to end, and stops it again before anything else launches (`internal/daemon/demand_route.go:33-36,393-401`). The app origin adopts the same rule for its own two labels.

### Data shape

```go
// launchedWorker is a worker an app operation started and has not yet seen
// end. Rollback stops it by ID, because a worker whose publication failed is
// in no catalog and label lookup cannot find it.
type launchedWorker struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type originState struct {
	// ... existing fields unchanged ...
	// Launched holds, per app ID, the workers its operations started that are
	// not yet known to have ended. Whole-record writes to Apps never touch it.
	Launched map[string][]launchedWorker `json:"launched,omitempty"`
}
```

`NewOrigin` initializes the map like the others. The label is stored because candidate rollback before the swap must stop the setup worker and leave the serving app worker alone. The two labels are `"app <id>"` and `"app-setup <id>"`, as today.

The list is bounded by construction. Rule 4 means a new entry for a label exists only after every earlier entry for that label was cleared, so each app holds at most one entry per label, two in total. Entries exist only for IDs that `Workers.Start` returned. This is cleanup intent for real app launch attempts, like `Commit` and `Candidate`. It is not a session catalog.

### Why a separate map and not `localApp` fields

`localApp` is replaced wholesale in four places. They are allocation at `origin.go:898`, the activation write at `:1105`, `finishActivation` at `:1173`, and `failUpdate` restoring `previous` at `:1351`. The last three write a copy taken before the operation's workers started or were waited on. A field on `localApp` would need a merge at every one of those writes, and the next whole-record write someone adds would drop it again. A sibling map keyed by app ID is touched only by append-under-`mu` and remove-by-exact-ID-under-`mu`, so no stale copy can overwrite it. Plan 002 asked whether app-local fields suffice. They do not, for exactly the reason the plan named.

`localApp.Session` and `updateCandidate.Session` stay as they are. They describe the serving worker and the candidate's setup for `inspect` and existing tests. The new list is the cleanup authority.

### Ownership rules in code shape

These sketches fix the order of operations. Names and error text are the executor's to choose.

```go
func (o *Origin) start(ctx context.Context, id, label, command, root string, env []string) (string, error) {
	if reason := o.startRefusal(id); reason != "" {
		return "", fmt.Errorf("app %s: not starting %s: app was %s", id, label, reason)
	}
	if _, err := o.stopLaunched(ctx, id, label); err != nil {
		return "", fmt.Errorf("app %s: not starting %s: an earlier worker may still run: %w", id, label, err)
	}
	session, err := o.config.Workers.Start(ctx, label, command, root, env)
	if session != "" {
		err = errors.Join(err, o.recordLaunch(ctx, id, label, session))
	}
	if err != nil {
		return "", fmt.Errorf("app %s: start %s: %w", id, label, err)
	}
	if reason := o.startRefusal(id); reason != "" {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maintenanceBudget)
		defer cancel()
		_, stopErr := o.stopLaunched(stopCtx, id, label)
		return "", errors.Join(fmt.Errorf("app %s: %s started after the app was %s", id, label, reason), stopErr)
	}
	return session, nil
}
```

`recordLaunch` appends under `mu` and calls `persist` with `context.WithTimeout(context.WithoutCancel(ctx), maintenanceBudget)`, the pattern `recordSetupFailure` already uses. A failed save keeps the in-memory entry and fails the start, so the caller's rollback still stops the worker by ID in this process.

`stopLaunched(ctx, id, label)` reads the label's entries under `mu`, calls `Workers.Stop` on each outside `mu`, and removes each entry whose stop returned nil. It returns the IDs it addressed and the joined errors. `stopLabel` becomes `stopLabel(ctx, id, label)`. It runs `stopLaunched`, then always runs today's `Find`, skips a found ID it already stopped, stops any other found ID, and joins all errors. `stop` keeps its two concurrent label goroutines and its `Session` clearing.

`runSetup` clears the setup entry after `waitSetup` returns an exit status of 0, saves, and calls `Workers.Forget` only if that save succeeded. A save failure fails the setup. A nonzero exit or a `Wait` error leaves the entry for rollback, where `Stop` on an ended worker returns nil at once.

`cleanup` keeps its stop and file order and moves `Forget` last:

```go
if err := o.stop(ctx, id); err != nil {
	return err
}
if err := o.removeAppFiles(id); err != nil {
	return err
}
o.mu.Lock()
// launched entries are empty here: stop cleared each one it verified.
delete(o.state.Apps, id)
delete(o.state.Launched, id)
// ... receipts as today ...
err := o.persist(ctx)
o.mu.Unlock()
if err != nil {
	return err
}
o.config.Workers.Forget(ctx, "app "+id)
o.config.Workers.Forget(ctx, "app-setup "+id)
return nil
```

If `o.state.Launched[id]` is non-empty at the delete, cleanup returns an error instead. That cannot happen while the caller owns the app operation, and the check keeps the invariant that no entry outlives its app record.

The daemon guard is a few lines in `internal/daemon/apps.go`:

```go
func (w appWorkers) Stop(ctx context.Context, id string) error {
	meta, err := worker.ReadMeta(filepath.Join(w.lifecycle.sessionsDir, id))
	if err == nil && !appWorkerLabel(meta.Label) {
		// The catalog retires ended session directories and their IDs are
		// reused. A record naming another kind of session means the app's own
		// worker ended long ago, and this ID now belongs to someone else.
		return nil
	}
	return w.lifecycle.stopSession(ctx, id)
}
```

`appWorkerLabel` accepts the `app ` and `app-setup ` prefixes. Label-found IDs always carry app labels, so their behavior is unchanged. An unreadable record falls through to `stopSession` exactly as today.

### Direct ID and label discovery contract

| Evidence | What it proves | Allowed consequence |
| --- | --- | --- |
| `Workers.Stop(exact ID)` returns nil | The lifecycle saw an exit record, or delivered `TypeKill` and then saw the exit record (`demand_sessions.go:70-93`). Or the daemon guard saw the ID reused by a non-app session. | Clear that entry. |
| `Wait(exact ID)` returns an exit status | `sessionExit` reported the worker ended. | Clear that entry. |
| `Workers.Stop(exact ID)` returns an error | Nothing. The worker may be alive, starting, or gone without proof. | Keep the entry. Keep files and record. Refuse launches under that label. |
| `Find(label)` returns an ID | A catalogued live worker carries the label. | Stop it, as today. |
| `Find(label)` succeeds empty | No catalogued worker carries the label. | Accepted only as "no unrecorded worker". It never clears a recorded entry. |
| `Find(label)` returns an error | Nothing. | Fail the stop, as today. |

`connectOwned` stays the stop path for exact IDs. No new discovery, socket scan, process scan, or protocol message is added.

### Transition table

`E` is the app's launched list for one label. "Files" means the app's or candidate's workspace.

| Event | `E` before | Action | `E` after | Files and record |
| --- | --- | --- | --- | --- |
| `start`, operation revoked or lease lapsed | any | Refuse before launching. | unchanged | unchanged |
| `start`, `E` non-empty | {X} | Stop X. On error refuse to launch. | {} or {X} | unchanged |
| `Workers.Start` returns `("", err)` | {} | Nothing to record. Caller rolls back by label, as today. | {} | rollback as today |
| `Workers.Start` returns `(X, err)` | {} | Record X and save, ignoring caller cancellation. Return the error. Caller rolls back. | {X} | rollback stops X before deleting files |
| `Workers.Start` returns `(X, nil)`, save fails | {} | Keep X in memory. Return the save error. Caller rolls back. | {X} in memory | rollback stops X before deleting files |
| `Workers.Start` returns `(X, nil)`, revoked meanwhile | {} | Record X, then stop X. | {} or {X} | caller rolls back |
| `Workers.Start` returns `(X, nil)` | {} | Record X and save. | {X} | operation continues |
| Setup `Wait` returns 0 | {X} | Clear X, save, then `Forget` the setup label. | {} | operation continues |
| Setup fails or times out | {X} | `recordSetupFailure`, then rollback. | {X} until rollback stops it | rollback |
| `stop`, `stopLapsed`, safety `overrule` | {X} | Stop X, then label lookup. Clear X on verified stop. | {} or {X} | files kept, as today |
| `resolveCandidate` | {X} | Save the restored record, stop exact IDs and labels, remove the candidate workspace, clear `Candidate`. Any failure returns before the next step. | {} or {X} | candidate kept until stops succeed |
| `failUpdate` restores `previous` | {X} | Whole-record write to `Apps` only. | {X} | previous record restored |
| `failCreate` and delete `cleanup` | {X} | Stop exact IDs and labels, remove files, delete record and list, save, then `Forget`. | {} | removed only after stops succeed |
| `ensureServer`, worker not found | {X} | Goes through `start`, whose gate stops X first. | {} then {Y} | unchanged |
| `ensureServer`, worker found as X | {X} | Uses X, as today. | {X} | unchanged |
| Origin restart | durable {X} | Loaded with the state. The Sync path that owns the app consumes it. | {X} | see crash table |

Across a failed update, server identity works out as follows. Before the swap, rollback stops only the setup label, so the serving worker's entry and process are untouched. After the swap, `failUpdate` marks the candidate `Replacing`, so rollback stops both labels, including the rejected replacement and any old server whose earlier stop failed. Only then does `ensureServer` relaunch the previous revision, and its `start` gate finds `E` empty. If any stop fails, `Candidate` stays, `recover` returns at `settleReady` before `ensureServer`, and a new update request stops at `resolveCandidate`. Nothing launches under that label until the stop succeeds.

A revoked operation cannot overwrite the list, because the list has no whole-value writes. If the operation does not yield, `overrule` calls `stop`, which now also stops the recorded IDs. A launch that was in flight sees the revocation in `start`'s second refusal check and stops its own worker, as today. Two actors stopping the same ID is harmless. `Stop` on an ended worker returns nil, and removing an absent entry is a no-op.

### Crash points

Workers survive a daemon crash (ADR 001). The origin lives in the daemon, so a crash is a daemon restart, and startup runs a successful catalog reconcile before maintenance (`internal/daemon/app.go:413`).

| Crash point | Durable state | After restart | Outcome |
| --- | --- | --- | --- |
| Before `Workers.Start` returns | No entry. A create has a `preparing` record. An update has `Candidate` without a session. | `deny` deletes and then cleans up the create. `settleReady` rolls back the update. Both stop by label. | Stopped if the worker became ready and was catalogued at startup. See limitation 1. |
| After `Start` returned, before the entry save completed | Same as above. | Same as above. | Limitation 1. This is the crash before a durable save that Plan 002 allows as a stated limit. |
| After the entry save, before rollback | {X} | Create: `deny`, then `cleanup` stops X. Update: `resolveCandidate` stops X. Activating server: `recover` calls `activate`, then `ensureServer`, which adopts X if catalogued and alive, or stops X through the gate and relaunches. | X is stopped or adopted as the live server. |
| After `Stop(X)` returned nil, before the clear was saved, files present or already removed | {X} with an exit record on disk, record | `cleanup` or rollback reruns. `Stop(X)` returns nil at once from the exit record, then label lookup, file removal, and record deletion follow. | Idempotent. `Forget` has not run, so the exit record still exists. |
| After files were removed, before the record deletion was saved | Record without files. | `cleanup` reruns. `RemoveAll` of a missing path succeeds. | Existing behavior. |
| After the record deletion was saved, before `Forget` | Nothing. | Ended app session directories stay until a later `Forget` or catalog retention. | Harmless leftovers. |
| After setup exited 0, before its clear was saved | {X}, record, candidate if an update | Rollback or retry calls `Stop(X)`, which returns nil. | Idempotent. |
| After a failed `Stop(X)` | {X}, files, record | Every Sync pass retries through the path that owns the app. No launch under that label. | Bounded. Visible as a Sync error naming X. |

### Limitations

1. A crash after a worker launched and before its entry save completed leaves only label discovery. That finds any worker that reached readiness, since startup reconciles the catalog. A worker that never wrote metadata is invisible to both paths.
2. A recorded worker that died before writing metadata or opening its socket can never be confirmed ended. `sessionExit` treats a missing record as proving nothing, and `connectOwned` cannot dial. `Stop(X)` fails on every pass. The app keeps its files and record, and Sync reports the error each pass. The demand route has the same outcome for its own uncertain sessions. Fixing it needs a lifecycle end-proof for launches that died before readiness, which belongs to Plan 11's session contract, not to app code. This design does not weaken `sessionExit` and does not add a timeout that certifies exit.
3. The daemon guard protects ordinary sessions, but not another app's worker. That needs a recorded entry for an ended worker to survive past catalog retention (7 days, or 500 newer exits, `catalog.go:405-411`) and its four-character ID to be reused by another app's worker. Every Sync pass clears entries for ended workers, so an entry only lives that long if Sync has failed for that app all along.
4. This design does not handle reaped-versus-zombie command processes. It does not resurrect anything after a host reboot. Rebooted hosts still report sessions as `interrupted`.
5. The Plan 07 cause stays unknown, as stated above.

### Implementation scope

The later executor may write only these paths, after 003 merges and this design passes review.

| Path | Change | Size estimate |
| --- | --- | --- |
| `internal/apps/origin.go` | `launchedWorker`, `originState.Launched` and its init, `recordLaunch`, `stopLaunched`, the `start` gate and recording, `stopLabel` with the app ID, `runSetup` clear and `Forget` order, `cleanup` order. | About 70 added and 15 removed lines. |
| `internal/daemon/apps.go` | `appWorkers.Stop` label guard and `appWorkerLabel`. | About 12 lines. |
| `internal/apps/origin_launch_ownership_test.go` | New regression tests R3 to R17 below. | New file. |
| `internal/daemon/apps_stop_guard_test.go` | New daemon guard test R13. | New file. |
| `.internal/audit/app-worker-ownership.md` | Record review, results, and final status. | Note only. |
| `.internal/plan/07-quality-and-security-wave.md` | One link from the `:256-263` item to this note. The item stays open. | One line. |

The two proof tests stay byte-identical. No change to `internal/apps.Workers`, `internal/protocol`, the lifecycle, the worker launcher, the catalog, `go.mod`, `.gates/baseline.json`, versions, or live state. No compatibility branch for older state files. A state file without `launched` simply loads an empty map.

### Regression matrix

Every app test registers cleanup before calling `Handle`, bounds each wait at five seconds or less, and closes any restarted origin it creates. Assertions check worker identity, files, and saved state, not only error strings.

| ID | Case | Setup | Required result |
| --- | --- | --- | --- |
| R1 | Proof, failed static create with setup ID plus error | Existing `TestAppPostLaunchFailureStopsKnownWorker`, unchanged | Passes. `stops` holds `7K3D`, the worker is gone, and the workspace is gone only after the stop. |
| R2 | Proof, actual adapter | Existing `TestAppWorkersPreservePostLaunchIdentity`, unchanged | Still passes. |
| R3 | Successful start | Static create with setup, then server create | The entry is saved before `Start` returns. The setup entry is cleared after exit 0 and before `Forget`. The server entry remains while it serves. |
| R4 | Empty-ID pre-start failure | `Start` returns `("", err)` | No entry. Rollback by label as today. No `Stop`. |
| R5 | Server label, ID plus error during create | Server create, `Start` for `app <id>` returns ID and error, `Find` empty | Exact `Stop` before workspace removal. |
| R6 | Failed update before the swap | Ready server app. Update setup returns ID and error. | Setup stopped by ID. Serving worker not stopped. Candidate removed. Previous record and `Session` restored. |
| R7 | Failed update after the swap | Replacement server returns ID and error | Replacement stopped by ID before the previous server relaunches. Exactly one previous-revision `Start`. |
| R8 | Direct-stop failure, then retry | `Stop(X)` fails until released | Files, record, `Candidate` and entry kept. Error names X. No new `Start` under that label, and an update retry is refused. After release one Sync clears the entry and removes files. |
| R9 | Entry save fails | Store fails the save that adds the entry | `start` fails. Rollback still stops X by ID in the same process. |
| R10 | Restart retry | Entry saved, operation interrupted, origin reopened from the same store with registered close | Sync stops X by exact ID for both a create and an update. |
| R11 | Caller cancellation | Cancel the request context while `Start` runs | Entry still saved. Rollback stops X. |
| R12 | Revocation | Sync revokes during a blocked update with X recorded, and the operation does not yield | `overrule` stops X by ID. The revoked operation launches nothing more. |
| R13 | Ordinary-session preservation | Daemon fixture whose metadata has an ordinary label at a recorded ID. App fixture with an unrelated ordinary worker alive. | `appWorkers.Stop` returns nil and delivers no `TypeKill`. The origin never stops the ordinary worker. |
| R14 | No double stop | Recorded X is also what `Find` returns | One `Stop(X)`. `TestOriginPartitionStopsOwnedWorkersAtLeaseDeadline` keeps its exactly-one assertion. |
| R15 | `Forget` after the durable clear | Fail the save after a successful stop | `Forget` is not called. The entry is retried on the next pass. |
| R16 | Whole-record restore keeps entries | `failUpdate` restores `previous` while X is recorded | X is still recorded after the restore. |
| R17 | Bound | Repeated failing launches with a failing stop | At most one entry per label. No second launch. |

### Commands for the implementation

Run on the host chosen through `machine-fleet`, with the pinned Go 1.27.3 toolchain and teardown installed first.

```bash
go test -race -count=1 -timeout=60s ./internal/apps -run '^TestAppPostLaunchFailureStopsKnownWorker$'
go test -race -count=1 -timeout=60s ./internal/daemon -run '^TestAppWorkersPreservePostLaunchIdentity$'
go test -race -count=1 -timeout=180s ./internal/apps -run '<names of R3 to R17>'
go test -race -count=1 -timeout=180s ./internal/daemon -run '^Test(Labelled|OwnedStop|DemandStopsAnUnpublished|AppWorkersStop)'
go mod tidy -diff
go test -race ./...
go vet ./...
./scripts/gates.sh
./scripts/verify.sh
git diff --check
git diff --name-only "$execution_base"
```

The first command must turn green with no edit to its test. The scope check must list only the paths in the scope table.

### STOP conditions for the implementation

- PR 324 is not merged, or the post-003 drift guard below shows changes to any function this design edits.
- Either proof test needs an edit to pass.
- The repair needs a change to `apps.Workers`, the lifecycle, the launcher, the catalog, `internal/protocol`, or a new dependency.
- A test needs a real worker process, live Mesh, owner data, or the installed daemon.
- Any regression shows an ordinary session stopped, or a launch under a label with an unresolved entry.
- Limitation 2 turns out to be common in the implementation's runs. Then stop and hand it to Plan 11. Do not add a timeout or a "missing record means ended" rule in app code.
- A gate fails twice after a reasonable correction.

### Post-003 drift guard

Run after PR 324 merges and before the first production edit.

```bash
git fetch origin main
gh pr view 324 --json state,mergeCommit --jq '{state, merge: .mergeCommit.oid}'
git diff --stat c47b35ce8a6e6e309bec9b99064230873ed86e69..origin/main -- internal/apps/origin_worker_ownership_test.go internal/daemon/apps_ownership_test.go
git diff c47b35ce8a6e6e309bec9b99064230873ed86e69..origin/main -- internal/apps/origin.go internal/apps/core_test.go internal/daemon/apps.go internal/daemon/lifecycle.go internal/daemon/demand_sessions.go internal/daemon/catalog.go internal/worker/launch.go .internal/plan/07-quality-and-security-wave.md .gates/baseline.json
```

Expect `MERGED` and an empty proof-test diff. In `origin.go`, expect only 003's hunks in `Sync` and `expireUploads`. At design time PR 324's head `0791e2c20666c993e94e5117525edac2861697e1` contained only its test file, and the 003 lane held an uncommitted 18-added, 7-removed diff confined to those two functions. Any hunk in `originState`, `NewOrigin`, `start`, `create`, `runSetup`, `failCreate`, `failUpdate`, `resolveCandidate`, `ensureServer`, `stop`, `stopLabel`, or `cleanup`, or any change to the listed daemon and worker files, is a STOP and needs this design refreshed. Record the execution SHA and the merge SHA in this note.

### Questions for the independent review

1. Is a sibling `originState.Launched` map the right home, given the four whole-record writes to `Apps`? Is two entries per app a real bound?
2. Is the daemon guard right to return nil, meaning "verified ended", for an ID whose record now names a non-app session?
3. Should limitation 2, a never-ready worker that leaves the app retained forever, block implementation until Plan 11 supplies an end-proof? Or is it acceptable as an error repeated each Sync pass, as the demand route already does?
4. Should `start` fail when the entry save fails after a successful launch? The alternative continues and relies on the next save.
5. Is clearing on a `Wait` exit status as safe as clearing on `Stop`? Both read `sessionExit`.
6. Should the `start` gate stop an unpublished live worker it recorded, or should `ensureServer` adopt it? This design stops it, because its launch reported an error.

### Coordination evidence checked

`decisions.tsv` and `STATUS.md` were read as evidence only and not edited. One claim needed a correction for this design. STATUS and the brief describe 003's repair as 23 production lines in PR 324. PR 324 itself still has only its test file at `0791e2c20666c993e94e5117525edac2861697e1`. The lane's uncommitted local diff is 18 lines added and 7 removed, in `Sync` and `expireUploads`. That does not change this design, but the drift guard above must read the merged diff, not the STATUS description. No other recorded decision conflicts with this design.

## Teardown receipt

The shell installs teardown before creating scratch or starting tests. Each named Go command runs in its own process group with a finite outer timeout. Cleanup reaps the owned commands, removes only the owned scratch, and verifies those process groups absent. Fixture cleanup logs confirm cleared synthetic workers, no origin gates, and the joined socket fixture goroutine.

The bounded batch exited 0 after validating the expected red test. A final adapter-only run passed after replacing unchecked deferred socket closes with an explicit ignored close result. `/work/tmp/m002-U0DImb` had 0 remaining logical bytes and was removed. Its four process groups were absent. The final adapter run removed `/work/tmp/m002-hpDqIO` with 0 remaining logical bytes and verified its process group absent. After the hook corrections, `final-validation/` repeated all four bounded commands with the same expected outcomes. It removed `/work/tmp/m002-dQEf6y` with 0 remaining logical bytes and verified all four owned process groups absent. The first before/after Mesh and Go process census matched exactly. The final adapter census briefly added Mesh PID 2431352, parent 2230, process group 2431352. That process was outside this run's owned group 2430880 and was preserved. It was already absent at the follow-up read. The heavy slot was released. Existing Mesh services and all shared caches were preserved.

Only the local three-file lane commit and concise proof evidence are retained for the coordinator's design handoff. The coordinator owns their removal after the green implementation absorbs the regressions and note. The earlier abandoned lane at `/home/shaul/.t3/worktrees/mesh/t3-5160db65` remains coordinator-owned and was untouched.

## Design-stage receipt

The design lane ran no Go test, build, formatter, integration script, or installed Mesh command. Its tree before the note equals proof commit `4c0121d9dbfed459724ce014494340e92798b8c3` exactly, current `origin/main` still equals the proof base, and both proof tests are unchanged, so the recorded `final-validation/` statuses still describe this tree. It read source, the audit bundle, PR 324 metadata, and the 003 lane's uncommitted diff, all read-only. It created no process, socket, scratch directory, or fixture. Its only outputs are this note in one local commit and `/work/reports/wave-20261101/mesh-audit/002-design/`. The shared checkout, the 003 lane, and the original proof worktree were not modified. The intentionally failing proof branch was not pushed or merged.
