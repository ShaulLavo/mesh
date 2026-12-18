# Deployment domains

Mesh is Tailnet-only. It has no public temporary apps, public serving, VPS-edge
tunnels, or separate SNI splitter. Public hosting belongs to Brine on `shaulavo.dev`.

Mesh reads `domains.json` beside `hosts.json` before the interactive picker and
ordinary client commands start. `MESH_CONFIG_DIR` selects that directory.
Otherwise Mesh uses `$XDG_CONFIG_HOME/mesh` or `~/.config/mesh`.

```json
{
  "primary": "new.example",
  "aliases": ["old.example"]
}
```

The primary domain supplies new app URLs. Aliases accept existing app and
management URLs during domain overlap. Configuration is immutable during a
process lifetime; restart each affected process after changing it. The daemon
opens a new service-catalog generation for an edited file when it starts, so
restart it after an edit; until then, commands that read the service catalog
report the change.

Before removing a domain, move everything that still uses it: private service
hosts (`mesh serve --private-host`), temporary apps, and the `sans` and
`privateNames` in `tls.json`. A stored service whose host leaves the policy
stops the daemon from starting. `legacyCertificateDomain` must name an accepted
domain; changing it does not move certificates, which follow the configured SANs.

Use canonical lowercase DNS names. Mesh accepts at most eight domains and rejects
duplicates, parent/child overlaps, IP addresses, unknown JSON fields, and files
larger than 64 KiB. These domains control acceptance only.

## Native private TLS (`--tls-config`)

Each Mesh daemon that serves private HTTPS manages its own explicit SAN set on
one loopback HTTPS listener (`--https-port`) using CertMagic and Cloudflare
DNS-01 (`--tls-config /absolute/path/tls.json`).

```json
{
  "environment": "live",
  "email": "owner@example.com",
  "acceptTerms": true,
  "sans": ["*.new.example", "*.mesh.new.example", "fregat.old.example"],
  "privateNames": ["desktop.mesh.new.example"],
  "zones": [
    {
      "domain": "new.example",
      "tokenFile": "/absolute/path/new-zone.token"
    },
    {
      "domain": "old.example",
      "tokenFile": "/absolute/path/old-zone.token"
    }
  ]
}
```

- **Explicit SAN allowlist only:** Unknown SNI is rejected during TLS handshake
  without triggering on-demand issuance.
- **DNS-01 challenge records only:** Mesh uses `libdns/cloudflare` scoped to
  `_acme-challenge` TXT records. Mode-0600 zone-scoped token files are required.
  Static A/AAAA records stay external.
- **Isolated `live` and `staging` storage:** Certificate state lives under
  `<StateDir>/private-tls/live` and `<StateDir>/private-tls/staging`. Staging
  never advertises live machine names.
- **Single listener:** Temporary apps (`*.<domain>`, `apps.<domain>`), custom
  private service hosts (such as `fregat.sprockt.dev`), and private machine names
  are served through the same `--https-port` listener behind verified Tailscale
  Serve PROXY ingress (`--tailscale-serve-proxy-protocol`).
- **Connection reuse:** A connection opened for one private host serves another
  when its certificate covers both. Each request passes the access check of the
  host it asks for. Any other mismatch between the SNI and a private service or
  app host gets `421 Misdirected Request`.

## Temporary apps on a publishing host (`--apps`)

Enable durable temporary apps on one publishing host daemon with `--apps`,
`--https-port`, `--tailscale-serve-proxy-protocol`, and `--tls-config`. App
definitions, permanent label and hostname reservations, owner receipts, and
uploads live in SQLite alongside `service_runtime`. Temporary server apps share
the daemon's route manager and positive loopback socket attribution (`app:<label>`
reserved internally; user route names reject `:`).

During domain overlap, newly created apps reserve hostnames on every configured
domain. Deletion and expiry retire the exact stored hostnames for that app
independently of today's domain policy.
