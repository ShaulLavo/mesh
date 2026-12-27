# 014. The host daemon starts the shared SSH helper

Supersedes the startup and placement decisions in
[010](010-shared-command-ssh.md). [001](001-workers-own-sessions.md) still
governs session lifetime.

## Context

The first pipe-mode client used to start the helper with its own environment
and resource limits. Moving the helper into a systemd scope could fail. Even
a successful move left the inherited limits in place and delayed readiness.
A local session created without a daemon and a locally recovered session also
inherited the launching job's slice. Stopping the slice killed the new scope.

## Decision

The Mesh daemon owns a private Unix listener per state directory. The first
connection wakes a detached helper. The daemon passes the listener and that
connection together, then waits to reap the helper before accepting again.
The kernel queues concurrent arrivals. The helper serves the first connection
through the same admission path as every other one. It inherits the daemon's
environment and limits. Only the helper holds outbound transports.

The daemon keeps the socket open across idle exits. A helper can finish its
commands while the daemon is down. On shutdown the daemon withdraws the
pathname without waiting for the helper. The replacement daemon owns a fresh
listener. A helper from an earlier generation may drain but cannot remove its
successor's socket. A distinct pathname leaves pre-upgrade helpers alone until
they expire. Clients that cannot reach a pool use the existing direct path.
This includes a package-only install, a daemon outage and a host without a
user manager or a running daemon. An explicitly started daemon works there too.

Delete client startup, both locks, the readiness pipe and the helper's scope
move. Keep the private peer, pipe and state checks, admission bounds, idle
expiry, cancellation and acceptance boundary from ADR 010. A failed start
closes the first connection. A client can retry before acceptance only.

## Installation, removal and updates

The Linux installer already enables a lingering user service with
`KillMode=process`. The macOS installer registers one job in the GUI or user
domain with `AbandonProcessGroup`. Detached children survive the restart
in [012](012-hosts-adopt-signed-releases-and-roll-back.md), including rollback.
Stopping and removing the daemon leaves no second service to unregister.
A stale socket after a crash must be reclaimable under the daemon lock.

Native socket activation would also give the helper stable limits and could
start it during a daemon outage. It needs a socket and service on Linux and
a socket-bearing agent on macOS. The updater swaps one executable. It never
runs the installer to register new jobs, reconcile the two launchd domains or
undo registrations on rollback. Requiring a reinstall would leave existing
hosts without pooling. The daemon can provide the same activation on both
platforms with the existing installation.

Replacing the client executable or restarting the local daemon leaves active
outbound commands alone. Restarting the destination daemon closes its SSH
connections. The caller reports failure, the remote process group is cancelled
and Mesh never repeats a dispatched command. A lost reply can hide an effect
that already happened. For long jobs use [keyed pipe sessions](../guides/agent-execution.md).
They already have separate output cursors, durable exit status and keyed stdin.
A script that needs live output must read pages as the job runs and check for
gaps. A closed reader leaves the job running.

## Session workers

The daemon already launches hosted sessions, including keyed jobs and standby
workers. Keep daemonless local shells and recovery. On Linux place each worker
in its own scope in `app.slice` before starting its command, including local
recovery. A client launching from a user manager job must fail before running
the command if placement fails. The managed daemon is already a stable parent
if memory isolation fails. Keep `internal/userscope` for per-session OOM
isolation and process accounting. Drop slice inheritance. On macOS and hosts
without a user manager, a private process session separates the worker from
the caller's process group. Workers still own their PTYs and exit records.

## Threat Model & Non-Goals

Expect concurrent same-user clients, a cancelled first caller, a stopped job
or job slice, an idle exit racing a new call, and a daemon restart. Trust the
local account and its service manager. Keep the listener local and private.
Do not depend on the initiating job's PATH or bus for shared SSH. A reboot,
loss of the user manager, a supervisor that kills all descendants outside its
process group, a compromised account and an explicitly killed worker or helper
are outside this guarantee. No wire change, command replay, server admission
change or new session protocol.

## Prior art

[systemd.socket](https://www.freedesktop.org/software/systemd/man/latest/systemd.socket.html)
uses one service per listener with `Accept=no`.
[go-systemd](https://github.com/coreos/go-systemd/blob/cdc130ba8d822c9f9ac1afa268804c1faf0f7157/activation/listeners.go)
converts inherited files to Go listeners.
[go-launchd](https://pkg.go.dev/github.com/tprasadtp/go-launchd) covers the
other manager's activation API. Mesh uses Go's standard descriptor handoff
for both. [tableflip](https://github.com/cloudflare/tableflip/blob/64983fb2d863b805bc6ddd0d1163b08c6e627a86/fds.go)
also separates inherited listeners from pathname cleanup. Its upgrade protocol
would duplicate Mesh's existing supervisor.

## Delivery and verification

1. Switch the helper and its clients together. Stop an isolated first caller
   during another command on Linux and macOS. Check the actual helper's parent,
   environment and limits, complete output and status, idle reactivation,
   direct operation and restart of each endpoint. Compare 21 alternating
   launches to the original 6.6 ms median, through the first serviceable request.
2. Fix worker placement. Stop a private job slice and verify the session still
   answers. Exercise a failed move, recovery, and a macOS job teardown.
3. Separately retry a release probe that never acquired a hosted runner.
   A probe that executed and failed must still block publication.
