# mesh

terminal sessions that outlive the connection

![](docs/images/mesh.gif)

start a command on any machine on your tailnet, close the laptop, pick it up from another machine or your phone. the session belongs to the host, not your terminal. losing wifi, killing `mesh` or upgrading the daemon doesn't touch the command

good for dev servers, long training runs, and claude code or codex sessions that should keep working while you're away. one picker for every machine

no central server. each host owns its sessions and traffic goes host to host over tailscale

## try it

mac

```bash
brew tap ShaulLavo/mesh https://github.com/ShaulLavo/mesh
brew install --cask ShaulLavo/mesh/mesh
```

linux

```bash
curl -fsSL https://raw.githubusercontent.com/ShaulLavo/mesh/main/scripts/install.sh | sh
```

then

```bash
mesh                # pick a host and a session
mesh pc             # new session on pc
mesh pc -r          # back to the latest one
mesh pc -- htop     # run one thing there
mesh add user@host  # put mesh on another machine
```

`ctrl+]` detaches. the command keeps running

## dashboard

in the works. `mesh dashboard --wall` turns a spare screen into a live view of every machine, session and service. ours is a raspberry pi on the tv

![](docs/plan/assets/dashboard-wall.png)

## more

- [updates](docs/updates.md), `mesh update` across the fleet
- [every terminal window in mesh](docs/terminals.md)
- [recover a workspace](docs/recovery.md) and [an exact agent conversation](docs/agent-recovery.md) after a crash
- [hibernate idle agents](docs/hibernation.md), and see what each session costs
- [wake a sleeping machine](docs/power.md) when you connect
- [ssh, sftp and scp](docs/remote-access.md), sessions from any ssh client
- [serve a dev server on demand](docs/serve-on-demand.md) and [reach a local app from outside](docs/reverse-tunnels.md)
- [macos](docs/macos.md), quarantine and file access
- [status](docs/plan/02-status.md) and [task briefs](docs/tasks/). `./scripts/verify.sh` runs the integration suite
