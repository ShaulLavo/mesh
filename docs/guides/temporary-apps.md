# Temporary apps

Temporary apps are private websites with a 24-hour inactivity deadline. Mesh
serves their content without adding a widget. App content, management pages,
pairing and WebSocket upgrades require HTTPS and a verified Tailnet connection.
Browser grants do not make an app reachable from the internet.

The examples use `new.example` from the configured
[deployment domains](../reference/deployment-domains.md). Replace it with your domain.

## Create and update

Create a website from source on an enrolled Mesh origin:

```sh
mesh app create pc ./site
mesh app create local screenshot.png clip.webm
mesh app create pc mock.html style.css image.png
mesh app create pc ./backend --setup 'bun install' \
  --run 'bun run start --host 127.0.0.1' --port 3000
```

Supply a directory to copy its contents, or select loose files to make a page.
Images and videos appear in a gallery; other files get download links. A single
HTML file becomes the app's index page. So does an HTML page supplied with its
assets: every other file is named in the page or in a stylesheet, script or other
text asset that the page uses. Any other selection becomes a gallery, which also
shows files the page doesn't use. Files keep their names, so pages and their
assets work in a gallery too. Only files that share a name, or that are named
`index.html` like the gallery itself, get a number in front. So does a loose file
named `_headers`: a gallery offers it as a download and doesn't apply its rules.
Use a complete
website directory for nested assets. Several HTML directories can also appear in
a gallery. A gallery refuses a link given by its own name; write `link/`, with a
slash at the end, to select the directory it leads to.

Use `mesh app update HOST ID SOURCE...` for revisions at the same URL. Both
commands support `--json`. Server recipes with `--run` or `--setup` require a
single source directory. Loose-file preparation uses the system temporary
directory, configurable with `TMPDIR`, and removes staging files after upload
or failure.

Use `local` for this machine. Remote operations use the publishing host's authenticated
Mesh SSH service, default port 2222. `--ssh-port` selects a different configured
port. Each publishing host owns its temporary apps, workspaces, workers, and idle
expiry locally in SQLite. Enable temporary apps on a publishing host daemon with
`--apps` (plus `--https-port`, `--tailscale-serve-proxy-protocol`, and `--tls-config`
for private Tailnet HTTPS). An unconfigured host rejects app commands before upload.
Mesh has no public service publisher, separate app registry host, or SNI splitter.

App and management names must resolve to the publishing host's private Tailnet
HTTPS listener, with native CertMagic DNS-01 certificates configured via `--tls-config`.
See [deployment domains](../reference/deployment-domains.md).

Creation returns a short URL such as `https://7k3d.new.example`. Source is
copied; your input directory remains yours. Mesh excludes environment files,
credentials and generated dependency/cache directories, rejects links and
unsafe archive paths, and defaults to a 64 MiB byte limit and 10,000 files.
Dependency installation requires an explicit setup command in the managed copy.

Use `--max-size` on create or update to set the byte limit for that upload:

```sh
mesh app create pc ./site --max-size 2GiB
mesh app update pc 7k3d ./site --max-size unlimited
```

The limit applies to both the compressed archive and total expanded file bytes.
Accepts integer bytes, decimal units such as `500MB`, and binary units such as
`512MiB` or `2GiB`. `0` and `unlimited` remove the byte limit. The 10,000-file
limit still applies. Repeat the option on updates that need more than the default.
Mesh saves the selected limit with the managed source; CLI and browser downloads
use it automatically. Source and transfer archives stay on disk, and the CLI
streams upload chunks from a temporary file in `TMPDIR`.

Server commands must bind only `127.0.0.1` or `::1`, on a free port from 1024 to
65535. Mesh supplies `PORT` and `HOST=127.0.0.1`, but the server must use a
loopback binding. Startup rejects wildcard, LAN and Tailnet listeners. Ordinary
`serve` routes cannot alias an app's port or managed directories, even before a
demand server has started. Choose a separate app port.

App commands run with the host's ordinary Mesh worker privileges. On Linux,
payloads default to `/work/mesh/apps`. Set daemon `--app-data-root` for a different
absolute workload directory. Mesh checks data SSD mounts and requires at least
128 MiB available before upload or setup. App caches and local data live with
the managed copy and are deleted with it.

For a dependency-free server example with shared SQLite favorites, see
[A little color room](../../examples/palette-server/README.md).

## Serve a static WebAssembly app

Put a plain text file named `_headers` at the top of the directory you upload.
This example enables cross-origin isolation for `SharedArrayBuffer` and
WebAssembly threads. It also lets the browser cache versioned assets for a year.

```text
/*
  Cross-Origin-Opener-Policy: same-origin
  Cross-Origin-Embedder-Policy: require-corp
  Cross-Origin-Resource-Policy: same-origin

/assets/*
  Cache-Control: private, max-age=31536000, immutable
```

Give each file under `/assets/` a new name when its contents change. Keep
unversioned files outside that directory or add a later rule with
`Cache-Control: no-cache`. With `require-corp`, resources loaded from other
origins must allow embedding. Check `crossOriginIsolated` in the browser console.

Mesh accepts a subset of the Cloudflare Pages format. Start a path at the
left margin and indent each header. A single `*` matches any text, including
slashes. Paths match the decoded request path without the query, so use `/`
for the home page. Later matches replace earlier values of the same header.
Blank lines and lines starting with `#` are ignored.

Only the four headers above are supported. The opener and resource policies
accept `same-origin`. The embedder policy accepts `require-corp` or
`credentialless`. Mesh keeps the rules file private and checks it on create
and update. Invalid rules or a file over 64 KiB stop publication. The previous
revision stays live after a failed update.

If Mesh finds an unsupported file when it starts, including one uploaded
before header rules were supported, the app returns `503`. Run
`mesh app inspect HOST ID` to find the problem in the rules file. Correct
the file in your source directory and run `mesh app update HOST ID ./site`.

To serve compressed files, ship the original and one or both compressed
copies beside it. For example, with the Brotli and gzip tools installed, run

```sh
brotli -f -o site/assets/main.wasm.br site/assets/main.wasm
gzip -c site/assets/main.wasm > site/assets/main.wasm.gz
mesh app create pc ./site
```

Keep fetching `/assets/main.wasm`. Mesh chooses an acceptable copy using
`Accept-Encoding` and sends the original media type. When preferences
tie, Mesh tries Brotli first, then gzip, then the original. Each encoding
has its own ETag. Byte ranges refer to the selected bytes. Rebuild compressed copies
whenever the original changes. Mesh serves the files as supplied and counts
all copies toward the upload limit.

## Open a private app

Connect your device to the Tailnet, then open the returned HTTPS URL. Mesh checks
the connection's verified client address before it evaluates owner or browser
authority. Caller-supplied HTTP forwarding headers cannot identify a device.
Apps reject requests that do not meet this private ingress policy, including
requests carrying a previously approved browser cookie.

Automatic owner access matches the device's Tailscale account to the app's
configured origin. Where browser approval is required, open
`https://apps.new.example` from a permitted Tailnet device. Click **Start pairing**
to get a one-use code. Opening or refreshing the page does not allocate a code.
Approve it on the owner host:

```sh
mesh app browser approve pc CODE
```

The terminal shows the browser's User-Agent summary, source IP and pending age,
then asks `Approve this browser? [y/N]`. Approve only a code requested in your own
browser. These details are unverified hints, not proof of identity. Empty or
negative answers cancel. Scripts can pass `--yes` to skip the human check.
Agents must not approve a code the owner did not ask them to approve.

Keep the pairing page open. It checks for approval and continues automatically.
Refreshes reuse the pending code until its ten-minute expiry or eviction.
Pending codes disappear on a registry restart; approved grants remain durable.
Pairing grants management rights for apps owned by that origin. An app view
uses a separate, app-scoped cookie. Management credentials stay on the management
host and are stripped before requests reach an app server.

Pairing has per-address and aggregate limits. Shared NATs and IPv6 delegations
share those limits. Pending capacity replaces an old unapproved code; approved
records are never evicted. If a code expires or is evicted, start again from the
pairing page.

```sh
mesh app browser list pc --json
mesh app browser revoke pc BROWSER_ID
```

Revocation invalidates browser grants and view cookies. App requests enforce
same-origin admission and framing policy. WebSocket upgrades require the app's
exact Origin. Apps must keep GET requests read-only and protect mutations from
legacy clients that omit browser headers.

Server and static apps control browser caching of assets with `Cache-Control`. Mesh
rewrites the policy to `private`, so `public, max-age=31536000, immutable`
reaches the browser as `private, max-age=31536000, immutable`. Use long
lifetimes only for files with a content hash in their name. HTML, errors and
responses without a policy use `no-store`. Opening a page always checks access
again. A `304` without a policy keeps the one the browser already stored.

## Manage the lifecycle

```sh
mesh app list pc --json
mesh app inspect pc 7k3d --json
mesh app update pc 7k3d ./site
mesh app renew pc 7k3d
mesh app download pc 7k3d ./saved-app.tar.gz
mesh app delete pc 7k3d
```

Updates keep the URL and app mode and renew the deadline. For a server, upload
a directory. Mesh reuses the command, port and environment. Pass `--env` to
replace the environment or `--run` with `--port` to supply a new server recipe.
Setup runs only when you pass `--setup` for that revision.

To switch a server to static files, run `mesh app update pc 7k3d ./site --static`.
To start a server for a static app, pass `--run` and `--port`.

Mesh checks the upload before replacing the working source. The app may pause
during a restart. Downloads write a new archive atomically and refuse to
overwrite an existing destination.

Admitted app HTTP traffic, streamed data and WebSocket application frames extend
the 24-hour deadline. Denied requests, management polling, idle upgrades and
WebSocket ping/pong do not. `renew` explicitly extends the deadline.

Expiry or deletion first commits withdrawal and retires the app's exact stored
hostnames in SQLite, cancels active HTTP and WebSocket streams, then stops its
managed worker and deletes managed source, dependencies, local data and retained
app output. Original source and external databases remain yours. If stopping the
worker or deleting files fails, cleanup stays pending and background sweeps retry
until complete. Expired names and hostnames are never reassigned or revived.

## Preserved widget source

The floating pill's source, generated assets, Go transformer and interaction
fixtures remain in `web/app-pill` and `internal/apppill` for reuse in another
project. Temporary apps do not inject it, serve its assets or expose widget
management routes. See the [widget source guide](../../web/app-pill/README.md).

Public sharing commands and APIs have been removed. Existing app source files
are preserved when upgrading; former sharing metadata cannot enable internet
access. Private named services keep their own routes. Public service publishing and
SSH reverse tunnels are removed.
