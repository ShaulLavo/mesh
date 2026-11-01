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

The Plan 07 item stays open, and its historical cause stays unconfirmed. This design adds one source fact and one conditional consequence.

The source fact is that `runSetup` saves `Candidate.Session` at `origin.go:1152-1157` only after `Origin.start` returns successfully, and no recovery path reads it. `resolveCandidate` at `:1371-1402` stops by label only. The comment at `:1141-1142` says the session is recorded "so a crash leaves it findable", and nothing consumes it.

The integration fixture does not show whether that save happened before its kill. `integration/temporary_app_update.sh:147-155` kills the daemon as soon as a `meta.json` names a live setup PID. The worker writes `meta.json` before it opens its socket and removes its launching marker (`internal/worker/worker.go:517-543`). So at the kill, the launcher may not have returned, and the origin may not have saved either `Candidate.Session` or any new ownership record. A worker still behind its launching marker is also skipped by the startup catalog scan (`internal/daemon/catalog.go:182-184`).

The conditional consequence is this. When the repair below has durably recorded a setup worker, candidate rollback stops it by its exact recorded identity before any label lookup. That removes one possible cause of the Plan 07 symptom, catalog discovery missing the setup worker at recovery time, but only for attempts whose record was saved. An attempt killed before that save still depends on label discovery, as today. Other possibilities stay untouched and unranked. Examples are a first maintenance pass that has not finished inside the script's 10-second poll, the stop budget, and the running, blocked, and zombie states the item asks to tell apart. The implementation PR links this note from the Plan 07 item and leaves the item open. A passing `integration/temporary_app_update.sh` run is one more data point, not a cause. No new broad recovery investigation is assigned.

## Design

This section is revision 2 of the implementation design Plan 002 asks for. It is pending a fresh independent review.

Revision 1, committed at `c57f2439dab43094693928ebed77458059ff4a8e`, received CHANGES REQUESTED from the independent Sol review at `/work/reports/wave-20261101/mesh-audit/002-review/REVIEW.md`. Its findings 1 to 3 showed that an ID-only stop contract, unchanged lifecycle retention, and per-app operation ownership could not deliver the promised guarantees. Revision 2 changes the architecture in three places and widens the private scope to the worker launcher, the catalog, and the lifecycle. The coordinator should treat the changed scope as needing approval with the fresh review.

### What changed from revision 1

| Review finding | Revision 1 | Revision 2 |
| --- | --- | --- |
| 1. A reusable four-character ID is not an identity | Prefix check on metadata label, fail-open on unreadable metadata, check-then-connect gap | An owner marker written into the session directory at reservation, before the worker starts. It holds the full app label and a random token. The origin records that token and compares the full marker before any exact-ID stop or wait. A missing or unreadable marker never leads to a stop. |
| 2. Retirement can delete exit evidence before the clear is durable | Moved `Forget` only | The marker also pins the directory. Catalog retirement and explicit removal refuse marked directories, so the directory, its ID, and its exit evidence stay until the origin durably records the end and then releases the marker. |
| 3. An unowned safety stop can outlive revocation and stop a newer launch | Assumed per-app operation ownership | A per-app fence registered when `preempt` times out. No new app operation begins until every fenced safety stop has returned. Entries also carry a generation, so a stale remover cannot erase a newer entry. `start` rechecks revocation after its slow gate. |
| 4. Regression gaps | 17 rows, placeholder selector | Named tests with exact assertions, and a selector command that fails when a name is missing. |

### Decisions

1. **Owner marker.** For app workers only, the launcher writes `.owner` in the reserved session directory together with the launching marker, before `cmd.Start`. Its content is the full label and a 128-bit random token from the daemon adapter. A pre-start failure removes it with the reservation.
2. **Retention.** `retireFinishedSessions`, `Catalog.Remove`, and `removeRetiredSession` skip or refuse a directory holding `.owner`. Because session reservation uses `Mkdir` (`internal/worker/launch.go:200-214`), a marked directory's ID cannot be reused, and its metadata, exit record, and socket path keep naming the same incarnation until the marker is released.
3. **Ownership record.** The origin records `{ID, Label, Token, Gen, Ended}` per app in `originState.Launched`, beside `Apps`. `Gen` comes from a persisted per-origin counter. `Token` comes from `Workers.Owner(ID)` right after `Workers.Start` returns. A failed `Owner` call still records the entry, with an empty token, so the ID stays owned.
4. **Identity before action.** Every exact-ID `Stop` or `Wait` first reads `Workers.Owner(ID)`. Only a marker with the entry's full label, and the entry's token when one was recorded, allows the stop. The marker cannot change between that read and the stop, because only the origin releases it and the origin never releases a marker while any stopper of that entry is outstanding (decision 7).
5. **Two-step end.** A verified end sets `Ended` on the entry that matches `{ID, Gen}`. The origin saves that, then calls `Workers.Release(ID, marker)`, then removes the entry and saves again. An entry marked `Ended` is never stopped again. A durably running entry always still has its marked directory, so a restart can prove the end again.
6. **Launch gate.** `start` refuses a launch while any running entry for that label cannot be verified ended. It rechecks revocation after that gate and again after the launch, as today.
7. **Release rule.** Only the holder of the app operation releases a marker, and only while no fence exists for the app.
8. **Fence.** When `preempt` gives up on a revoked operation that has not yielded, it registers a fence for the app under `mu` while that operation still owns the app. `beginOp` waits for the fence. `tryOp` reports the app busy. A later `preempt` waits on the fence like an operation, and joins it after `yieldBudget`. The fence is released when that safety stop returns. The revoked operation itself is not blocked, but it cannot release markers while the fence exists.
9. **Label fallback.** After exact IDs, every stop still runs today's `Find(label)`. A found ID already handled through an entry is skipped. Any other found ID is stopped as today. After a verified stop of a found ID with no entry, the operation holder reads its marker and releases it if it names this app's label. That drains workers whose launch crashed before the entry was saved.
10. **Recovery adoption.** `recover` returns early when the catalog lists a live server (`origin.go:1857-1862`), and `ensureServer` adopts a found server (`:1220-1233`). Neither calls the gate. A failed launch that the catalog later lists as live can therefore be adopted as the server, and its entry becomes the server's ownership record. The design promises that every failed launch is stopped before a replacement launch under its label, during rollback, and during cleanup. It does not promise to stop a failed launch that later serves.

### Data shape

```go
// launchedWorker is a worker an app operation started. It stays until the
// worker is proved ended and its owner marker is released, so rollback can
// stop it by identity even when no catalog lists it.
type launchedWorker struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Token string `json:"token,omitempty"`
	Gen   uint64 `json:"gen"`
	Ended bool   `json:"ended,omitempty"`
}

type originState struct {
	// ... existing fields unchanged ...
	Launched  map[string][]launchedWorker `json:"launched,omitempty"`
	LaunchSeq uint64                      `json:"launchSeq,omitempty"`
}
```

Whole-record writes to `Apps` at `origin.go:898,1105,1173,1351` never touch `Launched`. Entries change only by append under `mu` and by update or removal matched on `{ID, Gen}` under `mu`.

Two bounds hold separately. First, at most one running entry per label exists after any successful `start`, because the gate refuses to launch while an earlier running entry is unresolved. Second, every launch that returned an ID keeps an entry until it is proved ended, because removal matches `{ID, Gen}` and only follows a verified end. Ended entries wait only for the next operation holder outside a fence. The list is cleanup intent for real app launches. It is not a session catalog.

### Private interface changes

```go
// internal/apps
var ErrNoOwner = errors.New("app: worker has no owner marker")

type Workers interface {
	// existing Start, Stop, Find, Forget, Processes unchanged
	// Owner reads the marker written when the worker was reserved. It wraps
	// ErrNoOwner when the session directory or its marker is absent.
	Owner(ctx context.Context, id string) (string, error)
	// Release removes the worker's marker if it still equals marker, so the
	// catalog may retire the directory. A missing or different marker is not
	// an error.
	Release(ctx context.Context, id, marker string) error
}
```

`Start` and `Stop` keep their signatures. The unchanged proof test overrides exactly those two methods, and the origin must keep calling them for the proof to observe its behavior. The marker and the origin's identity check carry the expected full label and incarnation instead of a changed `Stop` signature.

The daemon adapter's `Start` generates the token and passes the marker content through `startLabelled` and `creationRequest` into `worker.LaunchConfig.Owner`. Demand routes pass no marker. `Owner` reads `paths.Owner(dir)` through an `os.Root` opened on the sessions directory. `Release` compares and unlinks the same file. `Stop` is unchanged.

### Identity and stop outcomes

| Marker read by `Owner(X)` | Stop result | Entry | Files and record |
| --- | --- | --- | --- |
| Full label and token match | `Stop(X)` returns nil | `Ended`, then released and removed | Cleanup may continue |
| Full label and token match | `Stop(X)` returns an error, for example missing metadata and no socket | Running | Kept. Error names X. |
| Full label matches, recorded token empty | As the two rows above | As above | As above |
| Marker names another label or token | No stop. The directory is a proven different incarnation. | Removed without a stop or release | Cleanup may continue |
| `ErrNoOwner`, the directory or marker is missing | No stop | Running | Kept. Error says X's identity cannot be proved. |
| Any other read error | No stop | Running | Kept |

A different marker proves a different incarnation because the origin releases a marker only after the matching entry is durably `Ended`, and the catalog cannot remove or reuse a marked directory before that. A missing marker on a running entry proves nothing. It can only come from restored old state or outside tampering, and both stay fail-closed. Missing metadata, a dead socket, an empty `Find`, and a timeout are never treated as an end.

`Wait(X)` keeps today's meaning, an exit status for that ID. It needs the same identity read first. `appWorkers.Wait` reports an error for the ended-without-status case at `internal/daemon/apps.go:143-147`, so only a returned status clears setup ownership. `Stop` also accepts the process-group-gone case at `demand_sessions.go:124-134`. Both are evidence about the marked incarnation, which is why the marker must outlive the clear.

### Order for one entry

1. `Workers.Start` returns `X`. The origin reads `Owner(X)`, appends `{X, L, T, Gen}`, and saves with `context.WithTimeout(context.WithoutCancel(ctx), maintenanceBudget)`. A failed save keeps the in-memory entry and fails the start.
2. A stopper snapshots running entries under `mu`, checks identity and calls `Stop` outside `mu`, and on nil sets `Ended` on the entry matching `{X, Gen}` under `mu`.
3. The operation holder saves. Failure leaves the durable entry running, and the marked directory still proves the end on the next pass.
4. Outside a fence, the holder calls `Release(X, marker)`. Failure leaves the entry `Ended`, and the next holder retries.
5. The holder removes the entry and saves. After a lost acknowledgement or crash here, the durable entry is `Ended` with its marker gone. The next holder calls `Release` again, which sees a missing or different marker and returns nil, then removes the entry. `Ended` entries are never stopped, so a reused ID is never touched.

Cleanup becomes: release download snapshots, stop both labels, remove app files, save, release markers, delete the record and its entries in one save, then `Forget` both labels. It returns before deleting the record while any entry remains. Candidate rollback becomes: save the restored record, stop the needed labels, remove the candidate workspace, save, release, clear `Candidate`. `runSetup` after an exit status of 0 sets `Ended`, saves, releases, removes the entry, saves, then calls `Forget`. A failed save fails the setup.

### Fence schedule

The review's schedule runs like this under revision 2. Update A is revoked by an offline lease lapse and does not yield within `yieldBudget`. `preempt` registers the fence while A still owns the app, then `overrule` snapshots X and starts stopping it. A unwinds and releases its operation. The registry recovers. Update B calls `beginOp` and waits on the fence. The safety stop finishes X and its label fallback finds nothing new, because no new operation could launch. The fence releases. B then obtains its fresh signed inspect, stops X, which is already ended, writes its refreshed record, and starts Y. Nothing that ran before B's operation began can stop Y or erase its entry.

The fence bounds itself. The safety stop runs under the per-app `maintenanceBudget` that `eachApp` already gives it. A blocked `Workers.Start` in A never holds `mu`, so the safety snapshot is not delayed by it. A worker A launches after the snapshot is stopped by A's own post-launch revocation check, as today.

### Transition table

`E` is the app's entries for one label. "Running" and "ended" refer to the entry flag.

| Event | `E` before | Action | `E` after | Files and record |
| --- | --- | --- | --- | --- |
| `start`, revoked or lease lapsed | any | Refuse before launching | unchanged | unchanged |
| `start` gate, running X | {X running} | Identity check and `Stop(X)`. Error refuses the launch. Then recheck revocation. | {X ended} or {X running} | unchanged |
| `Workers.Start` returns `("", err)` | none running | Nothing to record. Rollback by label as today. | unchanged | rollback |
| `Workers.Start` returns `(X, err)` | none running | Read owner, record, save. Return the error. | {X running} | rollback stops X before deleting files |
| `Workers.Start` returns `(X, nil)`, save fails | none running | Keep X in memory, fail the start | {X running} in memory | rollback stops X |
| `Workers.Start` returns `(X, nil)`, revoked meanwhile | none running | Record, then stop X | {X ended} or {X running} | rollback |
| `Workers.Start` returns `(X, nil)` | none running | Record and save | {X running} | continue |
| Setup exits 0 | {X running} | Identity, `Ended`, save, release, remove, save, `Forget` | {} | continue |
| Setup fails or times out | {X running} | `recordSetupFailure`, rollback | until rollback | rollback |
| Owned `stop`, `stopLapsed` | {X running} | Exact stop, then label fallback | {X ended} or {X running} | files kept, as today |
| Fenced safety stop | {X running} | Same as owned stop. No save, no release. | {X ended} or {X running} | no record change |
| `resolveCandidate` | {X} | Save restored record, stop, remove candidate, save, release, clear `Candidate` | {} or retained | candidate kept until stops succeed |
| `failUpdate` restore | {X} | Whole-record write to `Apps` only | {X} | previous record restored |
| Delete or failed-create cleanup | {X} | Stop, remove files, save, release, delete record and entries, save, `Forget` | {} | removed only after stops |
| `ensureServer`, server found as X | {X running} | Adopt X, as today | {X running} | unchanged |
| `ensureServer`, no server found | {X running} | `start` gate stops X, then launches Y | {X ended}, {Y running} | unchanged |
| Restart | durable `E` | Loaded. The Sync path that owns the app consumes it. | same | see crash table |

### Crash points

Workers survive a daemon crash (ADR 001). The origin runs inside the daemon, and startup reconciles the catalog before maintenance (`internal/daemon/app.go:413`), skipping launching reservations.

| Crash point | Durable state | After restart | Outcome |
| --- | --- | --- | --- |
| Before `Workers.Start` returns, or before the entry save completes | No entry. The worker, if launched, has a marker. | A `preparing` create: the first Sync pass asks the registry to delete it (`origin.go:1803-1806`). A later pass sees status `deleted` and runs `cleanup`, which finds the worker by label if the catalog lists it, stops it, and releases its marker. An update candidate: `settleReady` runs `resolveCandidate` in the first recovery pass, by label. | Stopped if catalogued. A worker that ended or never became ready before being found keeps its marked directory. See limitation 1. |
| After the entry save, before any stop | {X running} | Create: delete request, then cleanup on a later pass stops X by identity. Update: `resolveCandidate` stops X. Activating server: `recover` calls `activate`, then `ensureServer`, which adopts X if catalogued and alive or stops it through the gate and relaunches. | Stopped or adopted as the server. |
| After `Stop(X)` returned nil, before `Ended` was saved, including a failed write | {X running}, marked directory with exit evidence | The next stop checks identity and `Stop(X)` returns nil from the retained evidence. | Proved again. The marker kept the directory. |
| After the `Ended` save committed but its acknowledgement was lost | {X ended} | The next holder releases and removes. | No stop. |
| After `Release`, before the removal save | {X ended}, marker gone, directory may be retired and its ID reused | The next holder calls `Release`, sees a missing or different marker, and removes the entry. | Never touches the reused ID. |
| After the removal save, before files were removed or the record deleted | No entry | Cleanup reruns as today. | Existing behavior. |
| After the record deletion save, before `Forget` | Nothing | Ended unmarked session directories wait for a later `Forget` or catalog retention. | Harmless. |
| After a failed `Stop(X)` | {X running} | Every pass retries through the path that owns the app. No launch under that label. | Bounded. A Sync error names X. |

### Limitations

1. A crash between launch and the entry save leaves no entry. If the catalog later lists the worker, label discovery stops it and releases its marker. If the worker ended or never became ready before anyone found it, its directory stays marked. `mesh rm` and catalog retirement refuse it, and the error names the marker. Each such crash leaves at most one small directory. Removing it needs the owner to delete the marker file by hand.
2. A recorded worker that died before writing metadata or opening its socket can never be proved ended. `Stop(X)` fails on every pass. The app keeps its files and record, and Sync reports the error each pass. This applies only to never-ready workers. A worker whose stop was already verified keeps its evidence under decision 2, so it is not in this class.
3. A host reboot leaves the marked directory. `sessionExit`'s process-group check can prove the end, unless the PID was reused by an unrelated group after the reboot. Then the stop fails closed as in limitation 2.
4. Restoring an older origin state over a newer one is unsupported. A restored running entry whose marker was released stays fail-closed under the "missing marker" row. It is never stopped and never cleared automatically.
5. The Plan 07 cause stays unknown, as stated above.

### Implementation scope

| Path | Change and why | Size estimate |
| --- | --- | --- |
| `internal/apps/origin.go` | `launchedWorker`, `Launched`, `LaunchSeq`, `ErrNoOwner`, `Owner` and `Release` on `Workers`, identity-checked `stopLaunched`, two-step end and release helpers, `start` gate and rechecks, `stopLabel` with app ID and fallback release, `runSetup`, `resolveCandidate`, `cleanup` order, the fence in `preempt`, `beginOp`, `tryOp`, `overrule`, and `yieldBudget` as an origin field so tests can reach the non-yield path | About 180 added, 30 removed |
| `internal/daemon/apps.go` | Token generation and marker in `Start`, `Owner`, `Release` | About 45 |
| `internal/daemon/demand_sessions.go` | `startLabelled` takes the marker. Demand passes empty. | About 4 |
| `internal/daemon/lifecycle.go` | `creationRequest.owner` into `LaunchConfig.Owner` | About 3 |
| `internal/daemon/catalog.go` | Skip marked directories in retirement selection and refuse them in `Catalog.Remove` and `removeRetiredSession`. Needed because decision 2 is the only way to keep evidence and ID until durable release. | About 15 |
| `internal/worker/launch.go` | `LaunchConfig.Owner`, written beside the launching marker in reservation and removed with a failed reservation. Needed so the marker exists before any ID is visible. | About 12 |
| `internal/paths/paths.go` | `Owner(sessionDir)` | 1 |
| `internal/apps/core_test.go` | `fakeWorkers` gains `Owner` and `Release` that know only IDs it launched | About 25 |
| `internal/daemon/apps_test.go` | `guardedAppWorkers` gains the two methods | About 4 |
| New `internal/apps/origin_launch_ownership_test.go`, `internal/daemon/apps_owner_test.go`, `internal/worker/launch_owner_test.go` | Regression matrix below | New files |
| `.internal/audit/app-worker-ownership.md`, `.internal/plan/07-quality-and-security-wave.md` | Review record and results. One link from the Plan 07 item, which stays open. | Notes |

The two proof tests stay byte-identical. No change to `internal/protocol`, the CLI command set, worker discovery, `go.mod`, `.gates/baseline.json`, or versions. A state file without the new fields loads empty values. No compatibility branch is added. `mesh rm` gains one refusal for marked directories, which is a user-visible error message on an existing command.

With the unchanged `fakeWorkers.Owner`, the first proof's synthetic ID `7K3D` has no marker. The origin therefore refuses to stop it, keeps the workspace, and returns the failure. The proof accepts that fail-closed outcome. Its companion test below proves the stop-before-delete path with a fake that does hold a marker.

### Regression matrix

All app tests are in `internal/apps/origin_launch_ownership_test.go` unless named otherwise. Each registers cleanup before calling `Handle`, closes any reopened origin, and bounds every wait at five seconds. Assertions inspect worker identity, files, and the saved state in the store, not only error strings.

| Test | Required assertions |
| --- | --- |
| `TestAppPostLaunchFailureStopsKnownWorker` (unchanged proof) | Passes through fail-closed retention, as explained above. |
| `TestAppWorkersPreservePostLaunchIdentity` (unchanged proof) | Passes. |
| `TestLaunchOwnershipStopsBeforeDelete` | Failed static create with setup ID plus error and a marked fake. Inside `Stop`, the workspace file still exists. Afterwards the workspace is gone, the saved state has no app and no `Launched` entry, and the marker was released before `Forget`. |
| `TestLaunchOwnershipRecordedBeforeOriginStartReturns` | The saved entry with the fake's token exists before `Origin.start` returns, for both labels. The setup entry is removed after exit 0, and only then is `Forget` called. The server entry stays while serving. |
| `TestLaunchOwnershipEmptyIDFailure` | `Start` returns `("", err)`. No entry, no `Owner` call, rollback by label. |
| `TestLaunchOwnershipServerCreateFailure` | Server create, `app` label returns ID and error, empty `Find`. Stop observes the workspace present, then it is removed. |
| `TestLaunchOwnershipFailedUpdateBeforeSwap` | Setup ID plus error. Setup stopped by identity. Serving worker not stopped. Candidate removed. Previous record and `Session` restored. |
| `TestLaunchOwnershipFailedUpdateAfterSwap` | Replacement ID plus error is stopped before the previous server's single relaunch. |
| `TestLaunchOwnershipStopOutcomes` | Subtests `confirmed-exit` (cleared), `missing-metadata-and-socket` (Stop error, entry and files kept), `empty-find` (entry kept, never cleared by Find), `find-error` (stop fails, entry kept). |
| `TestLaunchOwnershipIdentity` | Subtests `other-app-label` and `other-token` (no `Stop`, entry removed, files may go), `ordinary-session` (no `Stop`), `missing-marker` and `unreadable-marker` (no `Stop`, entry and files kept). |
| `TestLaunchOwnershipStopFailureRetainsAndRetries` | `Stop(X)` fails until released. Files, record, `Candidate`, and entry kept. An update retry is refused, and no `Start` happens under that label. After release, one Sync clears the entry and removes files. |
| `TestLaunchOwnershipRecordSaveFailure` | The save adding the entry fails. `start` fails, and rollback stops X in the same process. |
| `TestLaunchOwnershipEndedSaveFaults` | Subtests `failed-write` and `lost-ack`, using the `appPhaseFaultStore` pattern from `origin_recovery_test.go:156-166`. Inspect the store, reopen the origin, run Sync. Failed write: durable running, X proved again from retained evidence, then released. Lost ack: durable ended, released without a stop. `Forget` never runs before the removal save. |
| `TestLaunchOwnershipRestartRecovery` | Subtests `preparing-create` (pass 1 requests deletion and keeps files, pass 2 stops X by identity and cleans up), `ready-update-candidate` (pass 1 stops setup X, previous server untouched), `activating-server` (adopted when found live, otherwise stopped by the gate and relaunched once). |
| `TestLaunchOwnershipSetupInterruptedRecovery` | Successful setup start, interrupted `Wait`, empty discovery after reopen. Recovery stops the setup by its recorded identity and removes the candidate. |
| `TestLaunchOwnershipCancelledCaller` | Request context cancelled while `Start` runs. The entry is saved anyway, and rollback stops X. |
| `TestLaunchOwnershipFencedSafetyStop` | `yieldBudget` set to 20 milliseconds. Update A blocks in an uncancellable fake `Wait`. An offline lapse makes Sync fence the app. The safety `Stop(X)` blocks on a gate. A is released and unwinds. The registry recovers. Update B with a refreshed lease starts and blocks in `beginOp`. The test asserts no `Start` yet, releases the safety gate, then asserts the event log order: safety stop returns, fence releases, B starts Y. Y is alive at the end, never stopped, and its entry remains. |
| `TestLaunchOwnershipStaleRemovalKeepsNewerEntry` | Removing `{X, g1}` leaves `{X, g2}`. A fenced stop finishing after a newer launch does not remove that launch's entry. |
| `TestLaunchOwnershipRecordedAndDiscoveredStopOnce` | The entry X is also what `Find` returns. Exactly one `Stop(X)`. |
| `TestLaunchOwnershipWholeRecordRestoreKeepsEntries` | `failUpdate`'s restore keeps the entry. |
| `TestLaunchOwnershipOneRunningEntryPerLabel` | Repeated failing launches with a failing stop leave one running entry per label and no second `Start`. |
| `TestLaunchOwnershipFoundUnrecordedReleasesMarker` | A marked worker with no entry, found by label, is stopped, then its marker is released. |
| `internal/daemon/apps_owner_test.go: TestAppWorkersOwnerMarker` | Subtests `written-at-reservation`, `release-matching-only`, `release-missing`, `owner-missing-directory`. |
| `internal/daemon/apps_owner_test.go: TestCatalogKeepsOwnedSessions` | Age retirement, count retirement, a forgotten marker, and `Catalog.Remove` all leave a marked ended directory. Each removes it after `Release`. |
| `internal/worker/launch_owner_test.go: TestLaunchWritesOwnerBeforeStart` | The marker exists when the child starts. A failed `cmd.Start` removes it with the reservation. |

### Commands for the implementation

Run on the host chosen through `machine-fleet`, with the pinned Go 1.27.3 toolchain and teardown installed first.

```bash
names='TestLaunchOwnership(StopsBeforeDelete|RecordedBeforeOriginStartReturns|EmptyIDFailure|ServerCreateFailure|FailedUpdateBeforeSwap|FailedUpdateAfterSwap|StopOutcomes|Identity|StopFailureRetainsAndRetries|RecordSaveFailure|EndedSaveFaults|RestartRecovery|SetupInterruptedRecovery|CancelledCaller|FencedSafetyStop|StaleRemovalKeepsNewerEntry|RecordedAndDiscoveredStopOnce|WholeRecordRestoreKeepsEntries|OneRunningEntryPerLabel|FoundUnrecordedReleasesMarker)'
test "$(go test -list "^${names}\$" ./internal/apps | grep -c '^TestLaunchOwnership')" -eq 20
test "$(go test -list '^Test(AppWorkersOwnerMarker|CatalogKeepsOwnedSessions)$' ./internal/daemon | grep -c '^Test')" -eq 2
test "$(go test -list '^TestLaunchWritesOwnerBeforeStart$' ./internal/worker | grep -c '^Test')" -eq 1
go test -race -count=1 -timeout=60s ./internal/apps -run '^TestAppPostLaunchFailureStopsKnownWorker$'
go test -race -count=1 -timeout=60s ./internal/daemon -run '^TestAppWorkersPreservePostLaunchIdentity$'
go test -race -count=1 -timeout=180s ./internal/apps -run "^${names}\$"
go test -race -count=1 -timeout=180s ./internal/daemon -run '^Test(Labelled|OwnedStop|DemandStopsAnUnpublished|AppWorkersOwnerMarker|CatalogKeepsOwnedSessions)'
go test -race -count=1 -timeout=60s ./internal/worker -run '^TestLaunchWritesOwnerBeforeStart$'
go mod tidy -diff
go test -race ./...
go vet ./...
./scripts/gates.sh
./scripts/verify.sh
git diff --check
git diff --name-only "$execution_base"
```

The two proof commands must pass with no edit to either proof file. The scope check must list only the paths in the scope table.

### STOP conditions for the implementation

- PR 324 is not merged, or the post-003 drift guard shows changes to any function or file this design edits.
- Either proof test needs an edit to pass.
- The repair needs a change to `internal/protocol`, a new dependency, generic worker discovery, or any path outside the scope table.
- A test needs a real long-running worker outside the test's own scratch, live Mesh, owner data, or the installed daemon.
- Any regression shows an ordinary or another app's session stopped, an entry removed without a verified end or proven different marker, or a launch under a label with an unresolved running entry.
- Limitation 1 or 2 shows up in the implementation's own runs. Stop and report rather than adding a timeout or a "missing record means ended" rule.
- A gate fails twice after a reasonable correction.

### Post-003 drift guard

PR 324's pushed head is `229589c8d23f82a336f922be7c044879484960ea`, a draft at design time. Its diff against `c47b35ce8a6e6e309bec9b99064230873ed86e69` touches `internal/apps/origin.go` in `Sync` and `expireUploads` only (18 added, 7 removed) and adds `internal/apps/origin_upload_cleanup_test.go`. None of this design's functions overlap it. Run after PR 324 merges and before the first production edit:

```bash
git fetch origin main
gh pr view 324 --json state,mergeCommit --jq '{state, merge: .mergeCommit.oid}'
git diff --stat c47b35ce8a6e6e309bec9b99064230873ed86e69..origin/main -- internal/apps/origin_worker_ownership_test.go internal/daemon/apps_ownership_test.go
git diff c47b35ce8a6e6e309bec9b99064230873ed86e69..origin/main -- internal/apps/origin.go internal/apps/core_test.go internal/daemon/apps.go internal/daemon/apps_test.go internal/daemon/lifecycle.go internal/daemon/demand_sessions.go internal/daemon/catalog.go internal/worker/launch.go internal/worker/worker.go internal/paths/paths.go .internal/plan/07-quality-and-security-wave.md .gates/baseline.json
```

Expect `MERGED`, an empty proof-test diff, and in `origin.go` only the `Sync` and `expireUploads` hunks of the merged 003 head. Any other change to the listed files is a STOP and needs this design refreshed. Record the execution SHA and the merge SHA in this note.

### Questions for the fresh review

1. Is the owner marker the smallest sound way to give a short reusable ID an incarnation and keep its exit evidence, given that `Start` and `Stop` must keep their signatures for the unchanged proof?
2. Is "a different marker proves a different incarnation" sound, given that only the origin releases markers and only after a durable `Ended`?
3. Is the fence, which blocks new operations for at most one safety stop's `maintenanceBudget`, acceptable for owner requests that arrive meanwhile?
4. Limitation 1 can leave one marked directory per crash that only a manual marker deletion removes. Is that acceptable, or should cleanup's final `Forget` release this app's remaining markers on ended sessions?

### Remaining scope and product decisions

- Revision 2 needs private changes outside the app origin: the worker launcher, the catalog's retirement and removal, the lifecycle's creation plumbing, and paths. Revision 1's "no lifecycle change" boundary could not hold the guarantees. The coordinator should approve the wider internal scope together with the fresh review.
- `mesh rm` on an ended app worker whose marker is still held now fails with an error naming the app label. Those directories become removable once the app releases them.

### Coordination evidence checked

`decisions.tsv` and `STATUS.md` were read as evidence only and not edited. Revision 1 flagged that STATUS described 003 as 23 production lines while PR 324 then held only its test. PR 324 now has pushed head `229589c8d23f82a336f922be7c044879484960ea` with the 18-added, 7-removed `origin.go` change and its test. This design read only that immutable head, not the author's uncommitted state, and did not repeat its gate diagnosis.

## Teardown receipt

The shell installs teardown before creating scratch or starting tests. Each named Go command runs in its own process group with a finite outer timeout. Cleanup reaps the owned commands, removes only the owned scratch, and verifies those process groups absent. Fixture cleanup logs confirm cleared synthetic workers, no origin gates, and the joined socket fixture goroutine.

The bounded batch exited 0 after validating the expected red test. A final adapter-only run passed after replacing unchecked deferred socket closes with an explicit ignored close result. `/work/tmp/m002-U0DImb` had 0 remaining logical bytes and was removed. Its four process groups were absent. The final adapter run removed `/work/tmp/m002-hpDqIO` with 0 remaining logical bytes and verified its process group absent. After the hook corrections, `final-validation/` repeated all four bounded commands with the same expected outcomes. It removed `/work/tmp/m002-dQEf6y` with 0 remaining logical bytes and verified all four owned process groups absent. The first before/after Mesh and Go process census matched exactly. The final adapter census briefly added Mesh PID 2431352, parent 2230, process group 2431352. That process was outside this run's owned group 2430880 and was preserved. It was already absent at the follow-up read. The heavy slot was released. Existing Mesh services and all shared caches were preserved.

Only the local three-file lane commit and concise proof evidence are retained for the coordinator's design handoff. The coordinator owns their removal after the green implementation absorbs the regressions and note. The earlier abandoned lane at `/home/shaul/.t3/worktrees/mesh/t3-5160db65` remains coordinator-owned and was untouched.

## Design-stage receipt

Revision 1 and revision 2 ran no Go test, build, formatter, integration script, or installed Mesh command. Each started from a tree whose proof files are byte-identical to `4c0121d9dbfed459724ce014494340e92798b8c3`, on base `c47b35ce8a6e6e309bec9b99064230873ed86e69`, so the recorded `final-validation/` statuses still describe the proof. Revision 2 read the review, source, and PR 324's pushed head `229589c8d23f82a336f922be7c044879484960ea` read-only. It did not read the 003 author's uncommitted state. Neither revision created a process, socket, scratch directory, or fixture. Outputs are this note in local commits and `/work/reports/wave-20261101/mesh-audit/002-design/`. The shared checkout, the 003 lane, the review lane, and the original proof worktree were not modified. The intentionally failing proof branch was not pushed or merged.
