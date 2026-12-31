# Architecture decision records

One file per decision that has a real "why". The format is in each file. Do not edit an accepted decision. Supersede it with a new record and link both.

| ADR | Decision |
|---|---|
| [001](001-workers-own-sessions.md) | Workers own sessions, the daemon only coordinates |
| [002](002-absolute-byte-offsets.md) | Sequence numbers are absolute byte offsets |
| [003](003-single-attacher.md) | One attacher per session, steal on attach |
| [004](004-ssh-front-door-on-port-2222.md) | SSH is a front door on port 2222, not the transport |
| [005](005-mesh-keys-authorize-controls.md) | Mesh device keys authorize network controls |
| [006](006-tailnet-only-hosting.md) | Hosting stays inside the tailnet |
| [007](007-innermost-detach-key.md) | `ctrl+]` detaches the innermost session |
| [008](008-kept-routes-in-the-route-state-machine.md) | Kept routes live in the route state machine |
| [009](009-conservative-anchor-search-ranges.md) | Anchor pages advertise conservative search ranges |
| [010](010-shared-command-ssh.md) | Command SSH transports are shared through a private helper |
| [011](011-each-host-updates-itself.md) | Each host updates itself |
| [012](012-hosts-adopt-signed-releases-and-roll-back.md) | Hosts adopt signed releases and roll back on their own |
| [013](013-private-connections-serve-covered-hosts.md) | A private connection serves every private host its certificate covers |
| [014](014-shared-process-ownership.md) | The host daemon starts the shared SSH helper |
| [015](015-wake-setting-in-a-link-drop-in.md) | The wake setting lives in a drop-in for the active .link file |
