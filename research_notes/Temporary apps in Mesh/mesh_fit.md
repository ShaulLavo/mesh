# Temporary apps in Mesh

Research snapshot: repository commit 492ae745790c18da3243b16ca3557ceed077ae66. Read-only source inspection; no live configuration or DNS verification.

## What can Mesh already host and publish?

### Takeaway
Mesh already serves directories and proxies arbitrary local HTTP servers. Its reverse SSH tunnel is the closest existing mechanism to a throwaway app, because it serves an app at a whole hostname's root and removes the public route on disconnect.

### Cited Findings
- The implemented service kinds are static, files and proxy; a service stores durable route settings including public hostname, loopback listener ports and an optional demand recipe. [Service model](/work/projects/mesh/internal/serve/service.go:41)
- Ordinary public service URLs include both hostname and route path, such as https://blog.shaulavo.dev/blog. Private URLs use the per-host private hostname plus route path. [URL construction](/work/projects/mesh/internal/cli/serve_command.go:452)
- Ordinary edge routing matches both the declared hostname and the service prefix. Origin proxy handling strips the mount prefix before forwarding to the app and sets X-Forwarded-Prefix. [Edge route matching](/work/projects/mesh/internal/edge/proxy.go:444), [origin proxy](/work/projects/mesh/internal/serve/handler.go:270)
- Reverse tunnels reserve the whole public hostname, including every path, and cannot overlap an ordinary public service. The app stays on the connecting machine. [Tunnel documentation](/work/projects/mesh/docs/reverse-tunnels.md:3), [whole-hostname claim](/work/projects/mesh/docs/reverse-tunnels.md:24)
- A claimed hostname such as blog.shaulavo.dev connects to local port 3000 through stock ssh -R. Public URL is https://blog.shaulavo.dev, with no extra app mount path. [Tunnel example](/work/projects/mesh/docs/reverse-tunnels.md:29)
- The tunnel proxy preserves the request path and original Host header, setting forwarded host, scheme and client IP metadata. [Tunnel proxy](/work/projects/mesh/internal/edge/tunnel_proxy.go:38)
- Tunnel claim and activation require the Mesh identity in the edge's managed authorized_keys. This is publisher authorization, not visitor authentication. [Tunnel prerequisites](/work/projects/mesh/docs/reverse-tunnels.md:7)

### Inferences
- Hosting frontend plus backend needs no frontend-only execution model. A single HTTP application with /api routes can already sit behind a tunnel.
- A short shared-host path would reuse mount routing, but root-relative assets, absolute redirects and applications that assume / would still need prefix-aware behavior. Existing prefix stripping does not rewrite app-produced HTML, redirects or cookies.
- A per-app hostname avoids most app path-prefix compatibility issues and supplies a distinct browser origin for each app. This is browser isolation, not isolation of server execution.

### Gaps
- Live VPS edge configuration, wildcard DNS, certificates and selected front door were not inspected. Source capabilities do not establish current operational provisioning.
- File upload, building dependencies, workspace creation and application deletion are not supplied by the publishing mechanisms inspected.

## Which short URL forms fit current Mesh naming?

### Takeaway
The code uses shaulavo.dev, rather than the user's recalled shaul.dev. The shortest compatible form is a four-character app hostname such as 7k3d.shaulavo.dev; a sandbox marker can be part of that same DNS label.

### Cited Findings
- PublicDomain is hard-coded as shaulavo.dev. [Zone constant](/work/projects/mesh/internal/serve/service.go:25)
- Public names must be lowercase, have exactly one label below shaulavo.dev, and cannot be the apex or the reserved mesh label. [Name validation](/work/projects/mesh/internal/serve/service.go:330)
- Consequently, current validation admits 7k3d.shaulavo.dev, s7k3d.shaulavo.dev, and s.shaulavo.dev. It rejects 7k3d.s.shaulavo.dev and any hostname under shaul.dev. [Name validation](/work/projects/mesh/internal/serve/service.go:337)
- Mesh's private names use host.mesh.shaulavo.dev. Public names are routed through the VPS; private names resolve to tailnet addresses and reach the origin directly. [Existing name separation](/work/projects/mesh/docs/plan/03-serving.md:20)
- Session IDs already use four characters of Crockford base32, excluding I, L, O and U for easier transcription. IDs are cryptographically sampled. [ID generation](/work/projects/mesh/internal/session/id.go:9)
- Session launch detects collisions by atomically reserving a session directory and retrying generation when the directory exists. [Collision handling](/work/projects/mesh/internal/worker/launch.go:189)
- Public direct-TLS certificates use *.shaulavo.dev with state separate from the private wildcard. In proxy mode a separate front door handles TLS. [Certificate separation](/work/projects/mesh/docs/tasks/T13-public-edge.md:111)
- Mesh's public certificate manager changes ACME TXT records only; public A, AAAA and CNAME records are operator-managed. [DNS responsibility](/work/projects/mesh/docs/tasks/T13-public-edge.md:128)

### Inferences
- Four lowercase Crockford characters preserve session ID transcription benefits and satisfy hostname validation. The space contains 32^4 = 1,048,576 values. Collision retries are appropriate for a small collection; the ID is too small to act as a secret.
- s.shaulavo.dev/7k3d and s7k3d.shaulavo.dev are both 17 characters excluding scheme; 7k3d.shaulavo.dev is 16. A literal separate sandbox prefix is not necessary to achieve a short URL.
- The flat hostname s7k3d.shaulavo.dev gives a visible sandbox marker without nested wildcard certificate requirements. Nested 7k3d.s.shaulavo.dev would require changed validation and separate certificate/DNS provisioning.
- A new, shorter registered domain is a naming/product choice beyond existing compatibility. It may be justified by typing burden, but current source does not establish that the user owns shaul.dev.
- If random app hostnames are generated automatically, wildcard DNS or automated record creation becomes a missing piece. The existing wildcard certificate alone does not guarantee wildcard DNS.

### Gaps
- Whether a shorter domain is already owned is unknown.
- Namespace policy for reserving app IDs globally across multiple hosts, recycling IDs and avoiding bookmarked URLs silently changing owners is not defined by the current session ID implementation.

## What lifecycle and isolation exist today?

### Takeaway
Mesh has session-based on-demand process management, but currently forbids publishing those on-demand routes directly to the internet. Public route cleanup, app process cleanup and data deletion are separate concerns in current Mesh.

### Cited Findings
- On-demand routes run a command through the user's login shell, using chosen cwd and environment, and proxy HTTP and WebSocket traffic over loopback listeners. [On-demand guide](/work/projects/mesh/docs/serve-on-demand.md:3)
- Default idle window is 15 minutes. Open requests, keep-alives and WebSockets count as activity; HMR sockets keep an app alive. [Activity semantics](/work/projects/mesh/docs/serve-on-demand.md:45), [HMR behavior](/work/projects/mesh/docs/serve-on-demand.md:74)
- First connection starts the command as a labelled Mesh session. Logs can be attached to using its session ID. Readiness waits until all configured upstream ports accept. [Demand lifecycle](/work/projects/mesh/docs/serve-on-demand.md:41)
- Failure responds 502 with route, exit status and last output; the next connection may retry. A daemon restart adopts an existing session; after reboot the next connection starts a fresh session. [Failure and restart](/work/projects/mesh/docs/serve-on-demand.md:49)
- --run cannot be combined with --public in docs and normalizeDemand explicitly rejects PublicName for demand recipes. [User-visible restriction](/work/projects/mesh/docs/serve-on-demand.md:36), [implemented restriction](/work/projects/mesh/internal/serve/demand.go:148)
- Stop kills the session; listeners remain so a later connection restarts it. Unserve stops it, releases the ports and forgets the route. [Lifecycle commands](/work/projects/mesh/docs/serve-on-demand.md:65)
- Reverse tunnel disconnect returns hostname to 404 while leaving its reservation. Restart leaves claims inactive; silent connection failures get keepalive cleanup within 60 seconds. Explicit unserve releases a hostname. [Tunnel cleanup](/work/projects/mesh/docs/reverse-tunnels.md:46)
- Demand command start delegates to normal session creation and stop delegates to Mesh kill. [Session reuse](/work/projects/mesh/internal/daemon/demand_sessions.go:40)
- Worker execution uses exec.Command, cwd, env, and a new process session with a PTY. This execution code does not establish a container, separate uid, filesystem namespace or resource quota. [Worker spawn](/work/projects/mesh/internal/worker/worker.go:478)
- --isolate controls browser COOP/COEP headers for SharedArrayBuffer. [Isolate field](/work/projects/mesh/internal/serve/service.go:57)

### Inferences
- The transport work looks modest because whole-hostname proxying and process management exist. A coherent temporary-app lifecycle is still new work.
- The user's word sandbox should not imply OS containment unless an isolated execution mechanism is added. Existing --isolate is about browser cross-origin isolation.
- An absolute expiry, idle stop, manual delete and cleanup of files/builds/dependencies need distinct semantics. Present idle stop retains the recipe and can restart; tunnel disconnect retains hostname reservation.
- Merely wrapping an on-demand private listener in a public tunnel could circumvent the current explicit ban on public process-triggering. That combination should be a conscious exposure decision, not an accidental consequence.
- Arbitrary HTTP servers are supported by the publishing shape. Arbitrary internet TCP servers are outside the HTTP edge inspected.

### Gaps
- No end-to-end temporary-app concept with owned workspace, TTL, automatic public claim cleanup and data destruction was found in inspected code/docs.
- No code was run to prove arbitrary framework behavior through a candidate hostname or prefix. This was research, not implementation or acceptance testing.

