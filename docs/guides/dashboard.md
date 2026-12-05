# Dashboard

## Names and freshness

Each machine owns its name. "Cached name" means the dashboard is displaying a
saved owner declaration while it awaits a fresh authenticated name observation.
A reachable machine can show this marker because the name observation and the
connection have separate freshness checks. Metrics and catalog ages refer to
those readings. [Machine names](../reference/machine-names.md) describes the verification rules.

"Connecting" means Mesh is trying to reach the machine. "Unreachable" means the
connection failed. "Refused" means Mesh rejected the destination's identity or
name claim. A missing observation has no recorded reading; a stale observation
preserves an older one.

## Themes

`mesh dashboard` shows the fleet with the OLED high-contrast theme by default.
Use `mesh dashboard --wall --theme rose-pine` for a fullscreen view with a
one-run override. Valid themes are `current`, `rose-pine`, `rose-pine-moon`,
`oled`, `kanagawa`, and `gruvbox-material`.

Save the selection in the existing Mesh config, `~/.config/mesh/hosts.json`
(or `$XDG_CONFIG_HOME/mesh/hosts.json`; `MESH_CONFIG_DIR` overrides the directory).
Keep the existing `version` and `hosts` entries and add:

```json
"dashboard": { "theme": "oled" }
```

`--theme` overrides the saved setting. Truecolor terminals use the theme's
background and colors; ANSI16 consoles use semantic slots and faint graph fills.
The terminal's original color defaults return when the dashboard exits.

Kanagawa and Gruvbox Material status colors fail common color-vision checks; status words still communicate state.

## Provider quota

`mesh usage` and the dashboard read quota from one Mesh daemon. Use
`mesh usage --json` for scripts. A remote viewer uses its existing pinned
Mesh connection. If the collector goes offline, the dashboard can retain
the last readings and show them as stale. Reading usage does not wake the
collector or sign in to a provider.

On the collector, create a private `usage.json` beside `hosts.json` with
mode `0600`. Include only the sources you use. Paths are absolute and point
to existing local files.

```json
{
  "claudeCache": "/home/me/.claude.json",
  "codexAuth": "/home/me/.codex/auth.json"
}
```

Claude uses observations already recorded by its current login. Codex reads
quota using its existing access token. Mesh never renews it. Restart the
collector's Mesh daemon after updating `usage.json`.

A viewer uses its local daemon by default. To read another machine's quota,
set `usageCollector` in the viewer's `hosts.json` to that adopted machine's
exact Mesh identity. The viewer needs a full device grant on the collector.
Keep its existing `version`, `hosts`, and dashboard theme entries. If the file
contains an old dashboard usage feed URL, remove that field when switching
to a build that uses the collector identity.

On a Linux collector, add `"antigravityCLI": "/absolute/path/to/agy"` to
`usage.json` to include Antigravity. The collector only runs
`agy usage --json` on demand and waits at least five minutes after each
launch before running it again. The other machines read those same quota
windows through Mesh.

If Antigravity needs login, sign in outside Mesh on the collector, then
run `mesh usage rearm-antigravity` on that machine. Mesh remembers the time
of the previous attempt. After an interrupted probe, rearm waits for proof
that the old process exited. If that proof is unavailable, rearm after the
collector has rebooted.
