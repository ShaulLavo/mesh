# Update Mesh

The managed Mesh daemon checks GitHub for the latest stable release at startup
and once an hour. On the machine you want to update, run:

```sh
mesh update
```

The command asks the local daemon to check now. The daemon uses the owner's
Ed25519 public key in `mesh-update.pub` under the Mesh state directory
(`~/.local/state/mesh` by default). It verifies the signed release manifest and
the exact bytes of the binary for its platform before installing it.

Systemd or launchd restarts the daemon after installation. Detached workers
keep running, and clients can reconnect to their sessions. The previous binary
remains beside the managed executable as `mesh.previous`. Use it for recovery
only if it supports the current database schema.

The local dashboard reads its feed settings from `hosts.json`. Private domain
policy comes from `domains.json`. See the [deployment domain reference](../reference/deployment-domains.md)
for domain settings.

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
