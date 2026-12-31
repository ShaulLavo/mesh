# Status

> Scope update, 2026-10-08: Mesh is Tailnet-only on `sprockt.dev`. Public temporary
> apps, public serving and VPS-edge reverse tunnels are removed; public hosting
> belongs to Brine on `shaulavo.dev`. Public-edge/T13/T18 descriptions and checks
> below record former shipped behavior, not current supported features.

Updated 2026-10-09 for private temporary apps and dormant reusable widget source. Existing completion
and verification dates remain unchanged.

## Done

The session and transport core, live session inspector, terminal-window entry, product CLI,
Tailscale-provisioning SSH bootstrap, packaging, origin serving core and service
catalog, private DNS/TLS path, authenticated public edge, and the locked SSH
front door, sessions over SSH, read-only SFTP and SCP, and named reverse tunnels are complete.
Target-authorized wake, automatic LAN sender selection, Linux/macOS sleep
inhibition, and workspace crash recovery are also implemented. Physical
power-loss acceptance remains an operator check.

- `internal/protocol` — framing, control messages, bounded structured preview
  styles, and exact host/session containment paths shared by every transport
- `internal/session` — byte-offset replay ring, session IDs
- `internal/worker` — PTY ownership, Unix socket, attach/steal, bounded outbound
  queues, resize, signals, kill escalation, live process inspection, validated
  attachment-containment state, and `meta.json` lifecycle records
- `internal/terminal` — rendered screen snapshots for clean reattachment and
  bounded previews with structured terminal styles and OSC title/directory
  metadata (T01, T22)
- `internal/storage` — SQLite session, host, and cached-service store (T03, T14)
- `internal/daemon` — worker discovery, reconciliation, relay, lifecycle,
  signed certificate installation, service-only TLS, a bounded public request
  read deadline, and supervised origin/edge roles (T04, T12, T13)
- `internal/transport` — WebSocket transport with resume (T05)
- `internal/identity`, `internal/tailnet` — host keys, Tailscale discovery, and
  persistent raw TCP/443 forwarding verification (T06, T12)
- `internal/bootstrap`, `scripts/install` — SSH adoption, release selection,
  Tailscale provisioning, separate stdin-only auth-key and sudo-password paths,
  bounded remote output, identity verification, development-build version
  safety, and idempotent systemd/launchd installers (T08, T20)
- `internal/cli`, `cmd/mesh` — Cobra + Fang product surface, versioned host
  address book, concurrent live/cached host catalogs, remote create, attach,
  logs, kill, signals, live session inspection, launch-directory listing, the
  picker boundary, exact nested-containment discovery and pre-picker capture,
  and service preview, publication, listing, caching, and removal (T07, T09,
  T14, T22)
- `internal/tui` — Bubble Tea host/session picker with live/stale state, wake,
  new, resume, attach, selected-session details, current-screen preview, and
  frozen pre-picker previews for every known containing session, plus
  terminal-safe raw-mode handoff (T09, T22)
- Terminal entry — silent `mesh --window`, detached-only `--take`, compact
  resume prompt, local-first asynchronous picker, live nested detach ownership,
  interrupted-session relaunch and durable forgetting, and terminal setup
  instructions (T23)
- `.github`, `.goreleaser.yaml`, `scripts/install` — reproducible release
  archives, checksum-gated installers, systemd/launchd services, Homebrew Cask,
  immutable CI actions, seven-linter boundary checks, and retained packaging
  checks (T10)
- `internal/serve` — durable static, files, and loopback-proxy services; fuzzed
  shared root resolution; `os.Root`-backed file access; bounded public-directory
  inspection; live service controls and restart restoration (T11, T14)
- `internal/dnsname` — Cloudflare-owned private A/TXT reconciliation, bounded
  RFC 8555 DNS-01 issuance, atomic live/staging wildcard state, signed origin
  and private-name distribution, private app registry certificate isolation, and
  supervised Tailscale address rebinding (T12, T13, T14)
- `internal/edge` — signed complete route snapshots, durable ownership and
  liveness, authenticated status pages, fuzzed Host parsing, bounded
  proxy/direct-TLS front doors, and origin publication with exact
  acknowledgement (T13)
- `internal/sshd` — Charm SSH key-only access on discovered Tailnet addresses,
  the shared Mesh host key, live `authorized_keys` revocation, and daemon-owned
  shutdown, with local sessions, the shared picker, and scriptable `ls` (T15, T17)
- `internal/sshfs` — read-only SFTP and SCP over the live serving registry,
  synthetic service directories, and shared root confinement (T16)
- `internal/tunnel` — signed durable hostname claims, transactional cross-process
  outbox retries, bounded SSH reverse forwarding, and token-bound disconnect
  cleanup through the existing public edge (T18)
- `internal/recovery` — worker-owned rendered checkpoints, shell directory and
  history hooks, durable restart reservations, retained attempts, exact remote
  continuation, explicit command recipes, and previous-output access (T24)
- `internal/agentresume` — exact Codex and Claude identity capture, native launch
  and resume, provider hook setup, explicit binding, and verified recovery receipts
  shared by the CLI, pickers, WebSocket, and SSH (T25)
- `internal/procmem` and hibernation in `internal/worker`, `internal/daemon`,
  `internal/cli` — per-session memory, idle agent hibernation with resume on
  attach, `mesh hibernate` and `mesh gc` (T27)
- On-demand routes in `internal/serve`, `internal/daemon`, `internal/cli` —
  loopback listeners, a proxy route that starts its command as a labelled
  session on the first connection and stops it when idle, `mesh serve
  start|stop` (T28)
- `internal/wake`, `internal/wakeclient`, `internal/inhibit` — signed target
  permission, automatic LAN sender selection, conservative reconnect recovery,
  public-service wake, and child-process sleep inhibition (T19)

Verified 2026-08-30: clean formatting and module/generation diffs, the unlimited
seven-linter policy, `go vet ./...`, `go test -race ./...`, all three retained
parser fuzz targets, all eighteen scripts in `integration/`, and CGO-disabled
Linux amd64/arm64 and Darwin arm64 builds passing.

Verified 2026-09-01 after T20: clean module and formatting diffs, the full
seven-linter policy, `go vet ./...`, `go test -race ./...`, and all twenty
scripts in `integration/`. `scripts/check-t20.sh` also verifies the focused
provisioning contract and the installer harness.

Verified 2026-09-05 after T22: clean module and formatting diffs, the focused
T22 contract and Linux/Darwin cross-builds, change-scoped seven-linter checks,
`go vet ./...`, `go test -race ./...`, and all twenty-one scripts in
`integration/`. The retained session-inspection regression crosses a real
WebSocket, daemon lifecycle, Unix worker, process observer, and terminal
emulator without attaching or resizing the session. The integration runner
also isolates host configuration and Mesh nesting identity for each script, so
running it from inside a session cannot change detach keys or catalog output.

T22's current contract also carries the immediate-to-outer attachment path
through every attach, obtains that path from the containing worker, captures
each known containing screen before the picker renders, and preserves terminal
presentation as validated structured runs rather than raw ANSI. Focused tests
cover path bounds and cycles, rejection before attachment takeover, legacy
single-session fallback, frozen containing-session previews, plain-preview
fallback, and style isolation at the panel boundary.

Verified 2026-09-05 after T23: clean module and formatting diffs,
`go vet ./...`, `go test -race ./...`, all twenty-six scripts in
`integration/`, and CGO-disabled Linux amd64/arm64 and Darwin arm64 builds.
`scripts/check-t23.sh` retains the focused checks and five real-PTY scenarios,
including loopback WebSocket nesting, concurrent window claims, terminal crash
recovery, and interrupted-session relaunch with online and offline retirement.
Ghostty 1.3.1 validated the documented terminal command. Change-scoped checks
pass all seven linters; the full lint run reports eleven existing findings in
unchanged bootstrap, installer, and tag files.

T23 narrows pre-picker containment capture to local screens so local rendering
never waits for a remote host. Remote containing identities retain unavailable
frozen previews for that picker instance; ordinary remote inspections still
load on selection. Legacy detach hints go to stderr and leave terminal output
byte-for-byte intact.

Runtime feature availability normally follows the worker process version, not
only the installed binary version. The Linux and Darwin service definitions
preserve session workers when an installer restarts the daemon. For an older
worker that returns a plain inspection, the new daemon replays only that
worker's bounded raw ANSI stream at its observed PTY size and uses recovered
styles only when every row matches the authoritative inspection. No guessed
highlighting is applied, and the client never receives raw controls. A failed
match falls back to escaped plain text. A worker or daemon that predates
inspection yields an unavailable live view. A mixed-version containment path
supplies only the exact prefix available from chain-aware workers and the proven
immediate-session fallback; none of these cases attaches to or mutates the
inspected session.

Private origin names and wildcard certificates are operational, including
staging isolation and hot live rotation. The public edge is operational in both
loopback proxy and direct-TLS modes, including restart/offline ownership and
profile-isolated certificates. Real Cloudflare, Let's Encrypt, domain, tailnet,
and outside-tailnet acceptance remains an operator check because this
development machine has none of those credentials or peers. Step 9's shared
front door and session handler are complete. Its file and tunnel handlers remain.

Verified 2026-09-05 after T17: `go mod tidy -diff`, formatting checks,
`go vet ./...`, `go test -race ./...`, all 27 integration scripts, and
CGO-disabled Linux amd64/arm64 and Darwin arm64 builds. The stock OpenSSH
scenario verifies picker/attach handoff, resize, takeover across local and SSH
clients, shell survival after killing SSH, new sessions, and exit statuses.
SSH tests retain a 100-cycle goroutine check, independent channel cancellation,
and input EOF while output is blocked by an unread SSH channel.
All seven linters pass on changed lines. Full lint still reports eleven existing
findings in unchanged bootstrap, installer, and tag files.

The final review also preserves `--isolate` in cached service catalogs through
database migration 6 and a close/reopen regression. Client-side containment
checks protect preserved legacy workers from self-attachment. Nesting capability
propagates through the full attachment chain, and workers reject takeovers that
would break existing nested detach keys.

The integration run also exposed an exit race in one-shot kill requests. Workers
now wait for admitted kill responders to send their bounded acknowledgements
before returning, so process shutdown cannot discard a successful kill response.

## Complete tasks

Verified 2026-09-05 after T19: `go test -race ./...`, `go vet ./...`, clean module
and formatting checks, all 28 integration scripts, and CGO-disabled Linux
amd64/arm64 plus Darwin arm64 builds. `scripts/check-t19.sh` retains the focused
contract. Full lint reports only the same eleven findings in unchanged
bootstrap, installer, and tag files; changed and new code introduces none.
Real WebSocket tests cover permission and revocation; real process tests prove
inhibitor release after daemon SIGKILL. Physical wake/suspend and macOS power
assertions remain checks on the actual machines described in `docs/power.md`.

T01 vt snapshot · T02 outbound queue · T03 storage · T04 daemon · T05 websocket
transport · T06 host identity · T07 CLI surface · T08 ssh bootstrap · T09 picker
TUI · T10 packaging · T11 serving core · T12 private names · T13 public edge ·
T14 `mesh serve` · T15 SSH front door · T16 SFTP and SCP · T17 sessions over SSH ·
T18 reverse tunnels · T19 wake and sleep inhibition · T20 Tailscale provisioning · T22 live session
inspector · T23 Mesh as your terminal · T24 workspace crash recovery · T25 exact
Codex and Claude conversation recovery · T27 agent hibernation and session memory.

Verified 2026-09-05 after T24: `go test -race ./...`, `go vet ./...`, clean module
and formatting checks, all 34 integration scripts, and CGO-disabled Linux
amd64/arm64 plus Darwin arm64 builds. `scripts/check-t24.sh` retains the focused
contract and real Bash/Zsh, WebSocket, and OpenSSH recovery scenarios. A daemon
response-ordering regression also covers attachment rejection followed by resize.
Full unlimited lint reports only the same eleven pre-existing findings.
Physical power-loss acceptance and a wider real-process crash-boundary matrix
remain [documented validation limits](../tasks/T24-crash-recovery.md#delivery-notes).

Verified 2026-09-05 after T25: `go test -race ./...`, `go vet ./...`, clean module
and formatting checks, all 35 integration scripts, and CGO-disabled Linux
amd64/arm64 plus Darwin arm64 builds. `scripts/check-t25.sh` passes its focused
contract. Full lint still reports only the eleven existing findings. Authenticated
native recovery passed for both providers with the
[recorded confirmation limits](../agent-recovery-compatibility.md).

Verified 2026-09-06 after T16: `go test -race ./...`, `go vet ./...`, clean module
checks, all 37 integration scripts, and `scripts/check-t16.sh` passed. Stock
OpenSSH SFTP, modern SCP, and legacy SCP completed recursive downloads. The T25
dependency guard passed. Review regressions cover SCP sibling placement, literal
percent filenames, symlink resolution order, and descriptor-based FSTAT. A
2026-09-06 review also fixed legacy SCP closing before the client acknowledged
the completed transfer; 80 repeated stock-client downloads passed afterward. The
dependency checker verifies the two local patches against pinned upstream
archives. A GUI file-manager mount remains an unperformed manual check. Full
lint retains the eleven existing bootstrap and CLI findings.

## Build order coverage

Tasks are the unit of work; the ten build-order steps in `00-overview.md` are
the unit of completeness. Track both. A step with no task is invisible to a
task list, which is how step 6 stayed unbuilt while every task was green.

| Step | Tasks | State |
|---|---|---|
| 1 Local persistent session | T01, T02, T03, T04 | complete |
| 2 Remote session over Tailscale | T05, T06 | complete |
| 3 Product CLI | T07, T09, T22 | complete |
| 4 SSH bootstrap | T08, T20, T21 | complete |
| 5 Crash and restart recovery | T04, T24, T25 | implemented, with native agent compatibility limits |
| 6 Wake and sleep inhibition | T19 | complete |
| 7 Packaging | T10 | complete |
| 8 Serving | T11, T12, T13, T14 | complete |
| 9 SSH front door | T15, T16, T17, T18 | complete |
| 10 Mesh as your terminal | T23 | complete |

## Next

Approved 2026-10-08: [session contract and deployment boundaries](11-session-contract-and-boundaries.md) owns the remaining Mesh product, lifecycle, terminal-fidelity, reconnect and authority discussions transferred by Plan 336 Track H. [Plan 07's historical fixture failures](07-quality-and-security-wave.md#historical-fixture-failures) retain unresolved recurrence investigations. [Plan 09's transport comparison baseline](09-residual-hotspots.md#transport-comparison-baseline) owns comparative performance evidence. [Fregat Plan 296](https://github.com/ShaulLavo/fregat/blob/main/plans/296-mesh-update-recovery.md#remaining-helper-readiness-and-idle-cpu) owns helper readiness and Pi CPU verification. Tracker closure transfers execution ownership; it does not establish a causal fix.

Approved: [private temporary apps with short URLs](06-temporary-apps.md) remove
sharing APIs, public app dispatch and injected widgets. [T29](../tasks/T29-temporary-apps.md) records architecture, build and
validation. Production rollout and actual Safari-device verification remain
pending deployment. D30 records the authorized scope change from D22.

Approved: [agent interface, host and fleet context, and bundled skill](05-agent-interface.md).
Not started.

Approved: [native Mesh MCP](https://github.com/ShaulLavo/mesh/issues/318),
[owning-host MCP services](https://github.com/ShaulLavo/mesh/issues/319) and
[the local MCP gateway](https://github.com/ShaulLavo/mesh/issues/320). The wire
foundation and interoperability tests are in M1. The frontend, services and
gateway ship in later milestones. See [ADR 012](../../docs/adr/012-stateless-mcp.md).

T18 is complete. Its claims remain inactive across disconnects and edge restarts.
See [reverse tunnels](../reverse-tunnels.md) for the stock SSH command.

T25 now captures and resumes exact
native conversations on the owning host. Claude Code 2.1.261 confirms resume
through its hook. Codex CLI 0.153.4 direct TUI restores history but remains
unverified until a matching hook arrives. Shared Codex app-server clients require
explicit binding because hooks inherit the server's invocation environment.

T24 recovers a shell in its last saved directory, retains previous output and
attempts, and resolves exact remote targets from the Mesh CLI. SSH recovery stays
on its connected host. `mesh logs SESSION --previous` reads retained output.
See [workspace recovery](../recovery.md), [agent setup and recovery](../agent-recovery.md),
and the [native compatibility evidence](../agent-recovery-compatibility.md).

T19 closes the skipped power-control step. D25 and D26 record child inhibitors,
target-owned permission, automatic LAN sender selection, and the additive wake
protocol. The CLI, picker, and public edge now use the wake implementation.

Future agent compatibility work includes other provider versions, pending native
work, and a managed standalone Codex daemon. These are outside the tested support
matrix.

## Known defects

Found in review on 2026-08-30. All six are closed; the entry stays so nobody
rediscovers the tradeoff.

**Closed 2026-08-30.**

1. The daemon accumulated zombie workers. `Process.Release()` freed Go's
   bookkeeping, not the OS parent-child link. Reaped with `cmd.Wait()`.
   Covered by `integration/reaps_exited_workers.sh`.
2. `cli.Attach` leaked a goroutine per call: the SIGWINCH goroutine ranged over
   a channel nobody closed, and `relayInput` read stdin after `Attach` returned.
   This was blocking T17.
3. `relay.go`'s `forward()` held `sendMu` across the client write, so a slow
   client stalled every lane it owned. It has the bounded outbound queue now,
   matching what T02 did in the worker.
4. `mesh kill` printed `killed` up to 5s before it was true. Kill is synchronous
   and acknowledged now, per D6. Covered by `integration/kill_waits.sh`.
5. `protocol.Reader.ReadFrame`'s doc claimed the payload was valid only until
   the next call. It allocates fresh every call, and the doc says so now.
6. A child that stopped reading stdin could block its connection goroutine in a
   PTY write. Worker input now crosses a bounded queue, so detach and control
   frames remain responsive.

A later public-boundary review closed four more findings:

7. The stable-address limiter was described too strongly and its FIFO let new
   addresses evict live entries. IPv6 clients now share `/64` quotas, saturation
   preserves live entries, and the docs identify global and per-origin
   concurrency as the real protection against address rotation.
8. The public server bounded header time but not body time. It now has a fixed,
   generous 10-minute request-read deadline, returns 408 for an inbound body
   timeout, and deliberately leaves writes unbounded for streaming and
   WebSockets.
9. Static serving and directory scans resolved paths, called `Stat`, and then
   reopened them by name. Actual access now goes through an anchored `os.Root`
   and the same opened descriptor, with a regression that retargets a directory
   outside the root between check and open.
10. `ResolveRoot` and `canonicalPublicHost` now have retained fuzz targets. The
    accompanying parser boundary tests found an encoding-depth off-by-one, and
    the Host fuzz seeds found an accepted empty Host and a rewritten bracketed
    DNS Host; all three are closed.

A final operational and lint review closed six more findings:

11. The explicit lint allowlist omitted `errcheck`, `gosec`, and `bodyclose`,
    while global Staticcheck exclusions hid deprecation and boundary mistakes.
    All three linters and SA1012, SA1019, and SA2001 are active. The packaging
    contract locks that policy, and intentional exceptions are line-scoped.
12. Handler construction contained a panic-only default for an unknown service
    kind. It now returns an error. The same boundary sweep found and closed a
    scheme-relative directory redirect.
13. An unversioned development build could silently download `latest` during a
    cross-platform `mesh add`. It now reuses an exact local executable or sibling
    artifact and otherwise refuses to guess a release version.
14. The earlier security boundary relied on Tailscale WireGuard and ACLs for
    direct terminal WebSockets and Tailnet-only HTTP services.
    [D23](01-decisions.md#d23--mesh-keys-authorize-network-controls) now requires
    pinned-key TLS 1.3 inside the terminal WebSocket's binary stream. Both peers
    prove possession of their Ed25519 Mesh keys. The client checks its destination
    pin, and the daemon checks approved device grants in `authorized_keys`.
    [Device enrollment](../device-enrollment.md) approves grants on selected
    pinned hosts through a trusted system SSH administration connection.
    Tailnet membership and discovery grant no device access. Grant removal
    denies new admissions and retires active control connections while detached
    workers keep running. The shared outer HTTP listener and service URLs stay
    unchanged. Tailscale reachability, [HTTP service policy](03-serving.md),
    canonical private HTTPS, and browser-Origin refusal remain separate
    boundaries.
15. The Tailscale Serve setup command already ran when requested, but startup did
    not verify operator-managed state. Every private-HTTPS start now requires an
    exact persistent raw TCP/443 forward and rejects TLS/HTTP handling, PROXY
    protocol, Funnel exposure, and foreground shadows before publishing the
    private name.
16. SQLite stores signed 64-bit integers, but edge and session code crossed into
    unsigned sequence types without checking corrupt negative rows. Storage now
    validates every signed/unsigned sequence boundary and rejects values that
    cannot round-trip.

Cosmetic, nobody has bothered and nobody should make a task of it: `cli/attach.go`
hand-rolls `indexByte` where `bytes.IndexByte` exists; `cli/sessions.go` builds
paths by string concatenation where `launch.go` uses `filepath.Join`; and
`session/ring.go` shadows the builtin `cap`.

The review's earlier coverage figures predate T07. T07 replaced the command
dispatcher and added command-level coverage for host/session routing, stale
catalogs, picker actions, and remote controls.

## Rules for anyone picking up a task

Approved follow-up: [14: keep the fleet current](14-fleet-auto-updates.md).
The October 9 Pi incident was repaired live. Automatic enrollment, release
tracking, verified catch-up and deployment configuration delivery remain open.

Approved, high priority: [17: Mesh updates itself everywhere](17-automatic-updates.md).
Design written 2026-11-11 and corrected after review; thirteen units. It replaces
plan 14's binary rollout.

Approved for later: [15: preview a worktree from a link](15-worktree-previews.md).
It starts when the owner says Fregat has left its greenfield phase.

Approved for after the next release:
[18: keep a network card's name when waking is stored](18-wake-setting-files.md).
On Linux, a second `mesh wake allow` can rename the card at the next restart.

- Read `CLAUDE.md` and `docs/plan/01-decisions.md` first.
- All integration scripts must still pass. Add one if you add behaviour worth
  protecting.
- Do not change `internal/protocol` without saying so loudly: every component
  shares it. Additive fields are fine, renames are not.
- Update this file and the task brief when you land.
