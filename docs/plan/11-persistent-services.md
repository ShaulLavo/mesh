# Persistent background services

Status: Approved, 2026-10-03. Implement persistent process supervision in Mesh,
then migrate T3 Code on `omarchy` from its systemd user service to Mesh.
This document authorizes the implementation plan. The feature is not implemented
yet, and T3 Code stays on its working systemd service until the migration gate passes.

## Outcome

Mesh owns named background processes that start when the host's Mesh daemon starts,
keep running without clients, and restart after unexpected exits. The owner can
inspect, stop, restart, and read their output remotely through Mesh.

T3 Code is the first production consumer. After migration, Mesh controls its
server process. T3 continues to own threads, projects, provider sessions,
authentication, updates, and pairing. Preserve the existing private HTTPS address.

Use the existing detached workers, service registry, and host control transport.
Do not add another daemon, a per-process systemd unit, a central coordinator,
or a new dependency. Mesh's existing systemd or launchd service remains the host
entry point. On macOS, startup follows the existing login requirement. On Linux,
the user manager must have lingering enabled for startup without a login.

## Starting evidence

Source inspection covers the local checkout at `492ae74` and the newer
`origin/main` at `4fcd389`. The installed host binary reports `v0.1.149`,
commit `303036fe`. Begin implementation in a clean worktree from current main.
The primary checkout has unrelated edits. Preserve them.

Current Mesh behavior is documented in [Serve a dev server on demand](../serve-on-demand.md)
and [T28](../tasks/T28-serve-on-demand.md):

- `mesh local` survives disconnects but does not automatically relaunch an exited command.
- `mesh serve --run` starts on the first connection and stops after an idle window.
- A daemon restart adopts surviving workers. After a reboot, a request starts a fresh worker.
- A crashed served command waits for another request before restarting.
- `--idle 0` is rejected. A long idle window is not an always-running policy.

At current main, the former `internal/daemon/demand.go` is split into
`demand_manager.go`, `demand_route.go`, `demand_listener.go`, and
`demand_readiness.go`. Build on that split, including its ownership states
`ownsNothing`, `ownsLive`, and `ownsUncertain`. A failed or cancelled start can
still own a process. Never launch a replacement until the old process is proved gone.

## Define the lifecycle and control commands

Add one run policy with two lifecycle values: `on-demand` and `persistent`.
Existing recipes with no lifecycle field retain `on-demand`. Persistent recipes
also store a durable desired state, `enabled` or `disabled`.

Persistent service commands use the existing host and service selection patterns:

```bash
mesh service add omarchy t3code --run 'COMMAND' --cwd /work/projects/platform --disabled
mesh service ls
mesh service start t3code --host omarchy
mesh service stop t3code --host omarchy
mesh service restart t3code --host omarchy
mesh service logs t3code --host omarchy
mesh service remove t3code --host omarchy
```

These are the commands to implement, not commands available today.
`add` defaults to enabled and starts immediately. `--disabled` registers a recipe
without starting it, which makes a migration reviewable before stopping the old supervisor.
Re-registering an identical definition is idempotent and retains its desired state.

Use the existing registry for both service forms:

- A named process has a command and directory, with no required HTTP route or port.
  Add a process service kind. Its name identifies the registry entry, not a URL.
  It never creates an HTTP route, DNS record, or public endpoint by itself.
- A served process keeps its existing route and listeners. Add
  `mesh serve ... --lifecycle persistent` to select the same supervisor policy.
  Existing `mesh serve` commands continue to default to `on-demand`.

Reuse the service selection, mutation, authorization, and log paths behind both
command surfaces. Refuse name collisions instead of replacing another service kind.
Keep the current restriction on combining a managed `--run` with `--public`.

| Action | Persistent service behavior |
| --- | --- |
| Add enabled recipe | Persist, then start without waiting for traffic |
| Start | Persist enabled, cancel backoff, adopt or start one worker, and wait for startup |
| Stop | Persist disabled first, cancel pending starts, then stop and confirm process exit |
| Restart | Stop the owned process, prove it ended, then start once with enabled state |
| Remove | Disable and retire ownership, then forget the recipe after cleanup succeeds |
| Read logs or attach | Observe the worker without changing desired state |
| Kill its session directly | Restart it if enabled; tell the owner to use service stop for a durable stop |

Requests cannot reactivate a disabled persistent service. Served routes return
a stopped-service response while disabled. Keep today's request-driven restart
behavior for on-demand routes, including `mesh serve stop`.

## Extend the existing runtime

Generalize the internal launch recipe from demand-only to a shared run recipe.
Migrate callers together and remove the old internal type when the migration is
complete. Keep the existing wire `run` object and decode existing stored recipes.

Add lifecycle, desired state, and optional readiness ports to the domain model.
For served recipes, derive readiness ports from current targets and listeners.
For named processes, allow repeated `--ready-port PORT` flags without exposing
those ports. Without readiness ports, report process liveness, not application health.
T3's recipe declares port `3773` so startup waits for its listener.

The coordinator reconciles an enabled persistent recipe toward one running worker:

1. Discover ownership before spawning. Adopt a matching live worker after daemon restart.
2. Start a fresh worker if none remains, including at boot. Previous rebooted sessions
   remain interrupted in history. Do not describe the new process as resumed RAM.
3. Keep the worker alive when HTTP connections reach zero. Never arm an idle timer
   for a persistent recipe. Exclude these workers from automatic hibernation and GC.
4. After an unexpected exit, schedule a restart independently of client traffic.
5. During daemon shutdown or upgrade, cancel supervisor work and release listeners.
   Leave workers alive for the next daemon to adopt.

Treat every exit, including exit code zero, as unexpected while desired state is
enabled. Explicit stop, restart, removal, and recipe replacement are controlled transitions.
Use restart delays of 1, 2, 4, 8, 16, 32, and then 60 seconds, with bounded jitter.
Reset consecutive failures after five minutes of stable running. Continue retrying
at the cap so a temporary dependency outage does not permanently disable T3.

Store failure count and the next restart deadline so restarting the daemon does
not reset a crash loop. Record each transition once. Expose `backoff`, its next
attempt time, exit code, restart count, and an owner-visible failure reason.
Preserve existing safeguards that keep process output out of unauthenticated HTTP errors.

Durable desired state is authoritative. Disable it before stopping, and never
let cancellation of the CLI request roll back that decision. Retain ownership
and cleanup state across crashes until the process group is known to be gone.
Serialize recipe generations so a delayed start completion cannot publish an
obsolete process as the current service. A stop timeout blocks replacement.
An unreadable worker record is uncertainty, not proof of death.

Keep existing workers and their output model. Bound retained ended-worker history
and preserve enough previous output to explain the latest failure. Do not poll
the fleet, scan all processes, or write unchanged state on every supervisor tick.
Publish transitions through the existing service watch path.

## Store and transport the policy safely

Extend `internal/serve`, `internal/protocol/control.go`,
`internal/protocol/service.go`, `internal/storage/services.go`, the service SQL
queries, generated sqlc bindings, and the CLI cache projections. Add the next
available Goose migration after rebasing. Do not assume a migration number from
this checkout.

Store the complete recipe, desired state, ownership recovery fields, and restart
deadline in the existing host database. Update definition equality, normalization,
preview, rollback, and all service conversions. Offline catalog rows retain the
lifecycle and desired state and identify runtime observations as stale.

Add an advertised capability for persistent service management. A new client
must refuse an older daemon that cannot enforce the policy. An older client must
not silently rewrite a persistent recipe as on-demand or erase its disabled state.
Reject incompatible full-definition updates while preserving supported read operations.
Prevent an older daemon from supervising a database with persistent recipes using
its request-driven rules. Gate database compatibility before listeners or workers start.
Include an explicit rollback procedure that disables or exports persistent entries
before downgrading. Do not silently change lifecycle on downgrade.

Owner control shows service name, lifecycle, desired state, observed state,
session ID, restart count, and last failure. Reuse the dashboard's service rows
and watch feed. Named processes have no URL. A stopped enabled service is unhealthy;
a deliberately disabled service is stopped, not failed.

## Execute in verifiable steps

1. **Persist the contract.** Add run policy, process service kind, durable state,
   protocol capability, migration, conversion tests, and downgrade guard.
   Gate: old stored on-demand routes keep their behavior, and disabled state
   survives database reopen and a legacy mutation attempt.
2. **Implement supervision.** Extend `demand_manager.go`, `demand_route.go`,
   `demand_sessions.go`, and readiness handling. Preserve ownership and retirement
   safeguards while adding boot reconciliation and crash backoff.
   Gate: one process exists through concurrent starts, daemon restart, and failed cleanup.
3. **Expose owner controls.** Add `mesh service`, served lifecycle selection,
   durable stop, restart, logs, catalog fields, and dashboard projection.
   Gate: a remote owner controls a process without attaching, and requests cannot
   restart a disabled service.
4. **Verify and release.** Extend on-demand regression coverage and add a persistent
   service integration script using isolated state and a controlled fixture process.
   Ship the next patch release. Do not select a minor or major bump.
5. **Migrate T3 Code.** Execute the handoff below only after the persistent service
   release and its acceptance checks pass. Keep the current T3 service until then.

Tests must cover traffic-free startup, zero connected clients, repeated crashes,
readiness failure, clean exits, stop during start, restart during backoff, durable
disable across daemon restart, recipe edits, removal with failed cleanup,
unreadable worker metadata, and restart adoption without duplicate workers.
Use a controllable clock for backoff tests instead of real-minute sleeps.
Verify named processes and served processes, local and remote control, and
continued ordinary on-demand idle shutdown. Run the repository checks:

```bash
go mod tidy -diff
go test -race ./...
go vet ./...
./scripts/verify.sh
```

Run a real Linux reboot acceptance check after saving current work. Record that
the enabled service starts without an incoming request. On macOS, verify logout
and login behavior and daemon upgrade adoption on an available Mac.
Do not claim either platform check from unit tests alone.

## Move T3 Code onto Mesh

The verified interim setup on 2026-10-03 is:

- Desktop package `t3code-bin` removed by the owner.
- `t3code.service` enabled and running as a systemd user service, with `Restart=always`.
- Linux user lingering enabled. Runtime version `0.0.44`.
- Standalone installation retained under `/work/t3code/runtime/versions/0.0.44`.
  The T3-generated service currently uses its existing copy under `~/.t3/runtime`.
- Canonical data at `/home/shaul/.t3/userdata`. Do not delete or relocate it during handoff.
- One backend listens on `127.0.0.1:3773`. Tailscale Serve maps the private
  `https://omarchy.tail183c90.ts.net:8444/` address to that port.
- `/work/t3code/setup/start-server.sh` starts the existing systemd service
  idempotently. It no longer starts a separate Mesh terminal backend.

The target recipe uses the standalone launcher and the same data directory:

```bash
mesh service add omarchy t3code \
	--run 'exec /home/shaul/.local/bin/t3 serve --host 127.0.0.1 --port 3773 --base-dir /home/shaul/.t3 /work/projects/platform' \
	--cwd /work/projects/platform --ready-port 3773 --disabled
```

This future command registers a process only. Preserve Tailscale Serve and the
existing port instead of creating another address or forcing clients to pair again.
Verify that the launcher still points to the standalone runtime on `/work`.
Keep future runtime downloads and large caches on a mounted data SSD.

Execute the handoff during an agreed interruption in agent work:

1. Record the running version, unit, launcher target, data path, and Tailscale mapping.
   Save the unit and make a consistent SQLite backup with the SQLite backup API.
   Preserve attachments, settings, and secret-file permissions. Never copy tokens
   into the plan or an issue.
2. Register the disabled Mesh recipe and inspect its normalized command, data path,
   readiness port, and ownership. Do not start it while systemd still owns T3.
3. Stop and disable `t3code.service`. Confirm that its launcher and server exited,
   the port is free, and no other T3 backend is using this data directory.
4. Start the Mesh service. Verify exactly one T3 backend, the same version and
   data directory, and the current HTTPS address from a remote client.
5. Check project and thread continuity and the authenticated WebSocket connection.
   Start a harmless agent task, disconnect every client, and verify that the task
   completes. Reconnect and check its result.
6. With no active agent work, verify crash restart and a Mesh daemon restart.
   Confirm adoption preserves the T3 process during daemon restart. Complete the
   host reboot gate and verify startup without opening T3 first.
7. Change `start-server.sh` to the idempotent Mesh service start command. Mark the
   systemd fallback retired in the setup notes. Keep its saved unit for rollback.
   Update this plan's status with release, commands, and acceptance evidence.

Do not use `t3 service install` after handoff. Run T3 in foreground mode inside
the Mesh worker so only Mesh supervises it. Keep T3 version updates explicit:
stage the runtime on `/work`, then restart through Mesh between agent tasks.
Audit T3's self-update behavior before enabling remote updates. A second supervisor
must never be installed as a side effect.

If acceptance fails, persistently stop the Mesh service and prove its backend
has exited before re-enabling and starting the saved systemd unit. Preserve the
data directory and Tailscale route throughout rollback. Do not run both supervisors.

## Completion gate

Finish when persistent process supervision ships, its lifecycle tests pass,
and T3 Code is migrated and verified under Mesh. Planning alone does not complete
the migration. General scheduling, package installation, application updates,
provider authentication, and public process launch remain outside this feature.
