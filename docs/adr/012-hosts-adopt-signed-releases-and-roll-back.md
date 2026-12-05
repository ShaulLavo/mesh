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
image survived an interruption. The trial commits when one daemon PID
answers on the expected digest with every configured listener ready for one
minute. For a same-schema failure, the watcher copies the previous
executable back, restarts the service through its native manager and waits
for the old daemon to answer. The failed tag is excluded from subsequent
checks. The same worker processes survive either restart.

An update that raises the schema can fail its health check, but its binary
stays installed. The old executable may not understand the migrated state.
Worker protocol changes require manual installation. Key rotation, fleet
sequencing, and a host reboot combined with an unstartable daemon are out of
scope.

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
readiness. A second, short-lived process can relaunch the watcher if it dies
after the service manager has stopped retrying. Host inspection shows the
latest trial status. The release path can remain independent of individual
host state.
