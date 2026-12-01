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

Fleet maintainers can follow the [final legacy bridge procedure](../../scripts/fixtures/legacy-bridge/README.md)
before publishing a signed successor.
