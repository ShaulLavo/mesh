# 012. Hosts adopt signed releases and roll back on their own

Status: accepted
Date: 2026-12-05
Supersedes [011](011-each-host-updates-itself.md).

## Context

Mesh verifies signed release manifests and leaves the previous executable on
disk. If the new daemon cannot start, the service manager can retry it but
cannot choose which binary to run. A daemon restart must preserve live
workers.

## Decision

Each host checks the latest stable release with the public key embedded in
its running binary. The updater checks that the candidate can use the
current worker protocol and that it does not downgrade the state schema. All
first-party installers and the watcher share a lock beside the managed
executable.

The previous executable supervises one trial recorded in
`update/trial.json`. The installed digest tells a recovering watcher which
image survived an interruption. An unready baseline cannot start a trial.
The trial commits when one daemon PID answers for one minute on the expected
digest with its configured listeners ready. Unix control, Tailnet control, and
SSH must reply. On macOS, readiness verifies that Tailscale IPv6
(`fd7a:115c:a1e0::/48`) listeners have bound and entered their accept loop
because local self-connections to the host's own Tailscale IPv6 address time
out; Tailscale IPv4 listeners still answer active probes. The private HTTPS
probe uses the bound loopback listener and
expects the normal refusal of that source. With PROXY enabled, it reports its
actual loopback address and passes the existing forwarder verification. App
hosts also require app-domain certificates. These checks do not measure a
remote Tailnet client's route or a published app's backend.

A daemon has four minutes to start that healthy minute. The watcher counts
them on the kernel clock that stops while the machine sleeps and ignores
changes of the date: `CLOCK_MONOTONIC` on Linux and `CLOCK_UPTIME_RAW` on macOS.
The trial record keeps the deadline as a reading of that clock together with
the boot ID, so a replaced watcher continues the same budget and a rebooted
machine starts a new one. Only an unhealthy answer, or none, ends the trial at
the deadline. A daemon that is healthy then gets to finish its minute. The
record also keeps since when that daemon has been healthy, so a replaced watcher
continues the minute.

For a same-schema failure, the watcher copies the previous executable back,
restarts the service through its native manager and waits for the old daemon
to answer. If the restored daemon cannot get ready by the deadline, the
watcher records failure and releases the lock. The failed tag is excluded
from subsequent checks. The same worker processes survive either restart.

An update that raises the schema can fail its health check, but its binary
stays installed. The old executable may not understand the migrated state.
Worker protocol changes require manual installation. Key rotation, fleet
sequencing, and a host reboot combined with an unstartable daemon are out of
scope. Losing both watchdog processes while no daemon can start also
requires manual recovery.

## Prior art

Mender's commit-or-rollback cycle uses a reboot as the trial boundary. Mesh
uses a daemon restart, with a health period similar to systemd's
boot-complete check. The two Go self-update libraries reviewed,
minio/selfupdate and creativeprojects/go-selfupdate, can replace an
executable but do not verify that the restarted service can answer. Mesh
keeps its existing signed staging path and uses systemd or launchd to restart.

## Consequences

Service managers continue to own daemon lifetime. The watcher owns the
trial and uses the Unix control socket to verify the daemon's actual
readiness. Linux leaves the detached watchdog processes alive with
`KillMode=process`. macOS does so with `AbandonProcessGroup`. The supervisor
can relaunch a lost watcher and clear a systemd start limit during rollback.
The daemon can rearm a trial on startup. This works on the retained bridge
unit and does not depend on a pre-start hook. A start limit prevents systemd
from running such a hook in the first place. Host inspection shows the
latest trial status.
