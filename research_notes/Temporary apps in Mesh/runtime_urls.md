# Ephemeral runtimes and short URLs

## What patterns already support arbitrary temporary HTTP servers?

### Takeaway
E2B and Vercel Sandbox both run real servers and publish a URL per exposed port. ngrok's agent endpoints are an even closer conceptual match when Mesh already runs workloads: attach a URL to a running server, keep it alive for the server's lifetime, and remove connectivity when its process ends.

### Cited Findings
- E2B's `getHost(3000)` produces a hostname such as `3000-i62mff4ahtrdfdkyn2esc.e2b.app`; its example starts a background Python HTTP server and fetches its contents. Public ingress terminates HTTPS at E2B and proxies HTTP by default, with optional HTTPS to the sandbox. [E2B public URLs](https://docs.e2b.dev/network/public-url)
- E2B provides an adjustable timeout and explicit `kill()`, with continuous runtime limits and pause/resume preserving state. Its lifecycle documentation currently lists one hour for Base and 24 hours for Pro. [E2B lifecycle](https://docs.e2b.dev/sandbox)
- E2B public URLs are accessible by default; `allowPublicTraffic: false` requires a per-sandbox access token supplied in a header. [E2B public access](https://docs.e2b.dev/network/restrict-public-access)
- Vercel Sandbox is isolated Linux compute in a Firecracker microVM, supports arbitrary distributions and system-privileged processes including Docker, and is persistent by default. [Vercel Sandbox overview](https://vercel.com/docs/sandbox)
- Vercel exposes up to 15 ports; `sandbox.domain(3000)` returns a public URL for a registered port. Creation defaults to a five-minute session timeout and persistence; `persistent: false` opts out. [Vercel SDK](https://vercel.com/docs/sandbox/sdk-reference)
- Vercel distinguishes duration of one running session from retention of filesystem state across sessions, with up to 24 hours per session on Pro/Enterprise and 45 minutes on Hobby. [Vercel duration and persistence](https://vercel.com/kb/guide/vercel-sandbox-duration-and-persistence)
- ngrok agent endpoints exist for the lifetime of their connected agent process and forward connections to that process. They can receive random URLs and support HTTP, HTTPS, TCP, and TLS; Cloud Endpoints have a different centrally managed lifetime. [ngrok agent endpoints](https://ngrok.com/docs/gateway/endpoints/agent-endpoints)
- Cloudflare Quick Tunnels print a random `trycloudflare.com` hostname for a localhost server without requiring an account or owned domain. They have no SLA, cap concurrent requests at 200, and do not support SSE. [Cloudflare Quick Tunnels](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/do-more-with-tunnels/trycloudflare/)
- Cloudflare Sandbox's tunnel API distinguishes random quick URLs changing at container restart from named tunnels whose chosen hostname survives restart and sandbox lifetime. Named tunnel cleanup needs the API token, otherwise tunnel and DNS resources may remain. [Cloudflare Sandbox tunnels](https://developers.cloudflare.com/sandbox/api/tunnels/)

### Inferences
- The useful category for Mesh is a temporary app/preview endpoint backed by a real process. It does not require adopting a new sandbox vendor if Mesh already supplies the compute and ingress.
- "Temporary" needs separate choices for process lifetime, URL reachability, and retained files/state. Vendors do not treat all three as the same thing, and sandbox now often means a resumable persistent environment.
- Avoid Quick Tunnels as Mesh's infrastructure substitute when existing ingress works, especially for streaming backends. Borrow their simple start-server/get-URL experience.
- For Mesh's existing durable hostname claims, expiration should remove the runtime and active route while retaining an ID tombstone. Name retention and route teardown are different operations. Parent coordinator supplied the local finding that disconnect currently preserves the hostname claim; this note does not independently verify it.

### Gaps
- Vercel's duration KB and SDK disagree about whether the `timeout` accessor means remaining time or configured duration. Do not include accessor details in user-facing recommendations; current SDK says use `expiresAt` for remaining time.
- No recommendation is made to buy these providers. They are pattern comparisons.

## Which short URL shape fits arbitrary apps best?

### Takeaway
Use a whole hostname per app. On the real domain, `abcd.shaulavo.dev` is the shortest of the suggested shapes and also the simplest for existing first-level hostname routing; `s-abcd.shaulavo.dev` buys a recognizable sandbox prefix for two characters.

### Cited Findings
- Browser origin is scheme, hostname and port; changing only a URL's path does not change origin. Browser storage including localStorage and IndexedDB is separated by origin. [Mozilla same-origin policy](https://developer.mozilla.org/en-US/docs/Web/Security/Defenses/Same-origin_policy)
- URLs starting `/` resolve from the hostname root irrespective of the page's current path. [Mozilla URL resolution](https://developer.mozilla.org/en-US/docs/Web/API/URL_API/Resolving_relative_references)
- Cloudflare Universal SSL in a normal full setup covers the apex and first-level subdomains. Deeper names require advanced/custom coverage. [Cloudflare TLS limitations](https://developers.cloudflare.com/ssl/edge-certificates/universal-ssl/limitations/)
- Cloudflare wildcard DNS can point many names at one ingress, and may resolve multiple label levels; this DNS behavior is separate from TLS wildcard coverage. Exact records take precedence. [Cloudflare wildcard DNS](https://developers.cloudflare.com/dns/manage-dns-records/reference/wildcard-dns-records/)
- Cookies with no Domain are host-only. A Domain cookie includes its subdomains; a sandbox on a subdomain can set cookies for a parent domain. Path does not establish a cookie security boundary. [Mozilla Set-Cookie](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Set-Cookie)

### Inferences
The following character counts are direct calculation, excluding `https://` and a trailing root slash. The coordinator verified the repository's actual domain is `shaulavo.dev`, rather than the spoken transcription `shaul.dev`.

| Shape | Characters | Implication |
| --- | ---: | --- |
| `abcd.shaulavo.dev` | 17 | Shortest, root works normally, separate browser origin per app, first-level TLS |
| `s-abcd.shaulavo.dev` | 19 | Same benefits, explicit prefix costs two characters |
| `s.shaulavo.dev/abcd` | 19 | Shared browser origin and app base-path complications |
| `abcd.s.shaulavo.dev` | 19 | Separate origin, but deeper TLS and routing support needed |

- A path proxy cannot transparently host every app. `fetch('/api')`, `/assets/...`, root redirects, and framework assumptions target `s.shaulavo.dev/`, outside `/abcd`. Base-path-aware apps can work, but that defeats the requirement to throw arbitrary servers at it.
- All path sandboxes on `s.shaulavo.dev` share localStorage/IndexedDB and same-origin privileges. A hostname per sandbox avoids this particular collision without increasing URL length versus a path.
- Sibling subdomains provide distinct origins, not distinct sites or absolute cookie isolation. If Mesh uses `Domain=shaulavo.dev` for sensitive cookies, serving arbitrary code below that domain needs attention. A sandbox prefix alone does not change this; check actual cookie scope before choosing the parent domain.
- A `/abcd` short link could redirect to a full sandbox hostname, but adds no value if the full hostname is already two characters shorter. It would only make sense with a newly bought much shorter domain.

### Gaps
- Whether `shaulavo.dev` uses Cloudflare Universal SSL must be checked locally; the deeper-name warning is conditional on that certificate setup. The coordinator reports existing Mesh ingress supports exactly one label below the domain.

## Are four-character random IDs workable?

### Takeaway
Four characters are fine as an address at personal scale if allocation checks uniqueness. They are too small to serve as a secret. Expired URLs should stay expired rather than silently point at a future app.

### Cited Findings
- Public accessibility and requiring authentication are separate controls in E2B. A public URL alone grants access unless access restrictions are enabled. [E2B public access](https://docs.e2b.dev/network/restrict-public-access)
- Browser state belongs to an origin, and changing a path does not create a new origin. [Mozilla same-origin policy](https://developer.mozilla.org/en-US/docs/Web/Security/Defenses/Same-origin_policy)

### Inferences
- Computed namespace sizes: lowercase letters only give `26^4 = 456,976`; a 32-character alphabet gives `32^4 = 1,048,576`; lowercase letters plus digits give `36^4 = 1,679,616`, about 20.7 bits.
- With 36 symbols, allocating 1,000 IDs randomly with no collision check has about a 25.7% probability of at least one collision, using the birthday approximation `1-exp(-k(k-1)/(2N))`. This is not a reason to lengthen the ID: check the registry and redraw on collision. Even after reserving 1,000 names, a new random draw collides only about 0.06% of the time.
- Case-insensitive hostnames rule out getting 62 distinct symbols from uppercase/lowercase/digits. A human-readable alphabet can omit ambiguous symbols, at modest namespace cost.
- Four-character IDs are enumerable. Treat public apps as public, or apply the owner's existing login independently from the short ID. Do not append a long access token simply to manufacture secrecy and then claim the URL is short.
- Reusing a hostname later can make old messages/bookmarks point to unrelated new code and reconnect new code with that hostname's browser state. Keep an inexpensive tombstone for each expired name, even after removing runtime and route. At personal creation rates a million-name namespace leaves room; extend length later if needed.

### Gaps
- Mesh's current session alphabet, allocator uniqueness enforcement, authentication behavior, and creation rate are outside this research lane; these affect the exact alphabet choice, not the hostname-over-path conclusion.
