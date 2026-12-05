# Update Mesh

The managed Mesh daemon checks GitHub for the latest stable release at startup
and once an hour. Run `mesh update` on the machine you want to check now.

The daemon uses its embedded Ed25519 public key to verify the release manifest.
It checks the downloaded executable against the manifest and confirms the
candidate can use the existing worker protocol and state schema.

During the trial, systemd or launchd restarts the daemon. Detached workers
keep running and clients can reconnect to the same sessions. The update
commits after the new daemon answers with all configured listeners ready
for one minute.

Run `mesh inspect HOST --json` to see the trial phase or result under
`data.host.update`. If the daemon cannot answer, the local record is
`update/trial.json` under the Mesh state directory
(`~/.local/state/mesh` by default).

If a same-schema update fails, Mesh restores the previous executable,
restarts the service, and skips the failed tag on the next check. An update
that raises the state schema stays installed after a failed trial and needs
a newer build or manual recovery. The previous executable is kept as
`mesh.previous` beside the managed binary.
