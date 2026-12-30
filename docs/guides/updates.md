# Update Mesh

The managed Mesh daemon checks GitHub for the latest stable release at startup
and once an hour. Run `mesh update` on the machine you want to check now.

The check reads the newest tag from the redirect of
<https://github.com/ShaulLavo/mesh/releases/latest>. It needs no GitHub login.
If GitHub is unavailable, limits requests, or has no complete release yet, the
daemon log gives the reason and the next check tries again.

The daemon uses its embedded Ed25519 public key to verify the release manifest.
It checks the downloaded executable against the manifest and confirms the
candidate can use the existing worker protocol and state schema. The current
daemon must report ready before Mesh starts a trial.

During the trial, systemd or launchd restarts the daemon. Detached workers
keep running and clients can reconnect to the same sessions. The update
commits after the same daemon answers for one minute. It has four minutes to
begin that minute. Time the machine spends asleep does not count. The Unix control socket
must answer, configured Tailnet control and SSH listeners must reply, and
private HTTPS must answer a bounded local request and pass the Tailscale
forwarding and certificate checks. On macOS, readiness verifies that Tailscale
IPv6 listeners have bound and entered their accept loop because local
self-connections to the host's own Tailscale IPv6 address time out; Tailscale
IPv4 listeners still answer active probes. A macOS host running an older daemon
that reports not ready for this reason needs one manual `mesh daemon install`
from a release containing this fix before `mesh update` can run normally. On a
PROXY listener, the probe uses its
actual loopback address through the normal forwarder verification and expects
the private route to refuse that source. Hosts serving apps also check the
app-domain certificates. The probe does not connect through Tailscale from
another device or check every published app.

Run `mesh inspect HOST --json` to see the trial phase or result under
`data.host.update`. If the daemon cannot answer, the local record is
`update/trial.json` under the Mesh state directory
(`~/.local/state/mesh` by default).

If a same-schema update fails, Mesh restores the previous executable,
restarts the service, and skips the failed tag on the next check. An update
that raises the state schema stays installed after a failed trial and needs
a newer build or manual recovery. The previous executable is kept as
`mesh.previous` beside the managed binary.

## Recover an interrupted trial

The watchdog survives ordinary daemon exits and restarts. If both watchdog
processes are lost and the service manager cannot start a daemon, run this
on the affected host as the service account:

```sh
~/.local/bin/mesh.previous update-watch --resume
```

If the service uses a custom state directory, set `MESH_STATE_DIR` to that
directory for the command. On Linux, use a shell with access to the service
account's systemd user bus. If the shell has neither `XDG_RUNTIME_DIR` nor
`DBUS_SESSION_BUS_ADDRESS`, set `XDG_RUNTIME_DIR=/run/user/$(id -u)` before
running the command. The recovery copy checks the trial record and
binary digests. For a same-schema failure it restores `mesh.previous` if
needed, then restarts the service. Leave the trial record in place. The
terminal result blocks another attempt at the same tag.

If the record ends with `restore_restart_failed` or `restored_not_ready`,
check the daemon log for the service manager or listener failure. Verify that
`~/.local/bin/mesh version --json` reports the record's `from.digest`, then
start the restored daemon. On Linux run:

```sh
systemctl --user reset-failed mesh.service
systemctl --user start mesh.service
```

On macOS, use `launchctl kickstart -k gui/$(id -u)/dev.shaulavo.mesh`.
Use `user/$(id -u)` in place of `gui/$(id -u)` if the service is loaded in the
user domain.

If the digest does not match, or the record says `after_migration`, install
a compatible release with `mesh daemon install` from that release's command.

## Publishing a release

The owner starts the Release workflow from the Actions tab after CI on
`main` passes. The workflow reserves the next patch release as a draft and
checks its binaries on Linux amd64, Linux arm64 and macOS arm64. It then signs
the update manifest, publishes the release as latest and updates the Homebrew
Cask PR.

Check `dry_run` to stop after the binary checks. A later dispatch for the same
commit reuses its draft. Rerunning the publish job checks the draft again
before signing. If the release is already published, the job updates the Cask
from the latest release.

The publish job signs with the `MESH_UPDATE_SIGNING_KEY` secret of the
`mesh-release` environment:

```sh
gh secret set MESH_UPDATE_SIGNING_KEY --env mesh-release -R ShaulLavo/mesh < ~/.config/mesh/mesh-update.key
```
