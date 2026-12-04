# Temporary app products

Research checked 2026-09-30 against current official pages. Search snippets sometimes described older product behavior; live fetched documentation is used below.

## Which products actually run a backend?

### Takeaway
Claude Code Artifacts are single-page published output; Cursor cloud environments and v0 VM-backed previews run real servers. Replit's temporary development URL is the closest simple app-preview precedent.

### Cited Findings
- **Claude Code Artifacts:** one self-contained HTML/Markdown page with no backend or multiple routes. Interactive inline JavaScript works; connector calls use the viewer's Claude-connected accounts. CSP restricts external network requests. The docs explicitly tell users to deploy on their own infrastructure for a backend tool. Example URL: `claude.ai/code/artifact/5fbea6f3-...`. — [Claude Code Artifacts](https://code.claude.com/docs/en/artifacts)
- **Claude chat Artifacts:** broader than inert frontend output: supports Claude calls, app connectors, and persistent personal/shared text storage capped at 20 MB per artifact. These platform features do not establish arbitrary user backend-process hosting. — [What are artifacts?](https://support.claude.com/en/articles/17153992-what-are-artifacts-and-how-do-i-use-them)
- **Cursor Cloud Agents:** isolated Ubuntu VMs with dependencies, startup commands, secrets and network access. Listening ports can be forwarded to the user's machine for preview. Publishing a live URL is a separate Vercel-backed deployment step. — [Cloud environment setup](https://prod.cursor.com/docs/cloud-agent/setup)
- **v0:** VM-backed chats run in Vercel Sandbox with Node.js, dependencies, terminal and framework-aware dev server; supports real server code, API routes and database connections. Sandbox and production deployment run on separate infrastructure. — [v0 Sandbox](https://v0.app/docs/sandbox)
- **Replit:** Run assigns a temporary internet-reachable `*.replit.dev` URL, shown in Preview. Publishing creates a separate running cloud snapshot independent of the editor; includes static, autoscale, reserved-VM and scheduled deployment choices. — [Preview](https://docs.replit.com/features/editor/preview), [Publishing](https://docs.replit.com/learn/projects-and-artifacts/replit-deployments)
- **Bolt:** supports JavaScript frontend and Node.js backend, explicitly excludes Python/PHP backend compatibility. Development uses StackBlitz WebContainers; publishing uses Bolt hosting with a `*.bolt.host` domain and optional managed databases. — [Supported technologies](https://support.bolt.new/building/using-bolt/browser-support), [Introduction](https://support.bolt.new/building/intro-bolt)

### Inferences
- Mesh's requested feature is best understood as an ephemeral running app/preview with a public route, rather than a restrictive single-file artifact viewer. Cursor's local forwarding alone would not meet phone/Mac independent sharing.
- General runtime support is a meaningful difference from Bolt/v0's documented Node-centric app workflows.

### Gaps
- No examined product documents a universally arbitrary backend runtime contract at the UI level; Cursor's Ubuntu environment is the broadest evidence.

## How do sharing and lifetime work?

### Takeaway
Products separate the life of code/state from the life of its process and shareable URL. Temporary compute is common; guaranteed anonymous access and deliberate destruction are independent choices.

### Cited Findings
- Claude Code artifact pages update at the same URL; start private and can be publicly shared without signing in. Organization public sharing needs an enabled policy. — [Claude Code Artifacts](https://code.claude.com/docs/en/artifacts)
- Generic Claude Help sharing documentation says new shared artifacts need a Claude account, with anonymous access only for legacy published chat artifacts. This conflicts with the Code-specific page above; do not assume identical behavior across surfaces. — [Share artifacts](https://support.claude.com/en/articles/9547008-share-artifacts)
- Cursor agent URLs share conversation/code/artifacts with teammates, requiring Cursor-team membership and repository access. These are session collaboration links rather than documented anonymously reachable hosted-app links. — [Cloud Agents](https://cursor.com/docs/cloud-agent)
- v0 sandbox files persist between sessions. A pooled sandbox initially lasts 30 minutes; activity/heartbeat adds 10 minutes when five minutes or less remain, up to a 24-hour absolute cap. On a later visit/action, v0 reuses available sandbox or recreates expired one. — [v0 Sandbox](https://v0.app/docs/sandbox)
- v0 chat access can be private, team-based, anyone with link, or anyone on web; public chat includes the chat history. Sandbox access follows chat sharing. — [Sharing](https://v0.app/docs/sharing), [v0 Sandbox](https://v0.app/docs/sandbox)
- Vercel production/preview deployment retention is configurable and otherwise unlimited; a preview deployment is not inherently a disposable short-lived sandbox. — [Deployment retention](https://vercel.com/docs/deployment-retention)

### Inferences
- The central product decision for Mesh is whether expiry destroys everything or only stops compute while keeping a recoverable app. v0 demonstrates the latter, which differs from literal throwaway hosting.
- Sharing only a runnable app is cleaner for this request than sharing its agent transcript/project by default.

### Gaps
- Cursor documentation inspected did not specify its VM expiry policy or an anonymous external preview-URL contract.
- Replit Preview documentation establishes temporary internet reachability but does not specify exact idle timeout or URL stability; do not infer a fixed duration.
- Bolt official pages examined establish preview versus publish but do not specify preview-link lifetime.

## What terminology and URL patterns are useful for Mesh?

### Takeaway
Use “sandbox” for the isolated execution environment and “temporary app” or “preview” for what the user opens. None of these app-focused products prioritizes manually typed four-character URLs.

### Cited Findings
- Claude Code uses “artifact” for one shareable page and long UUID-like path URLs. — [Claude Code Artifacts](https://code.claude.com/docs/en/artifacts)
- Replit calls development access “Preview,” uses `*.replit.dev`, and reserves “Publishing” for independently hosted snapshots. — [Preview](https://docs.replit.com/features/editor/preview), [Publishing](https://docs.replit.com/learn/projects-and-artifacts/replit-deployments)
- v0 calls execution environment “Sandbox,” app display “Preview,” and production hosting separate deployment infrastructure. — [v0 Sandbox](https://v0.app/docs/sandbox)
- Bolt publishes to a named `*.bolt.host` subdomain. — [Introduction](https://support.bolt.new/building/intro-bolt)

### Inferences
- A short URL is a Mesh-specific usability goal worth retaining, rather than copying these vendors' usually long session/generated URLs.
- Short app identifier and runtime identifier can be different: the human URL need not expose infrastructure-generated sandbox IDs.
- Whether a short link redirects or is the actual application origin matters technically; adjacent research should cover path routing, origin isolation, wildcard TLS and cookie scope before endorsing a shape.

### Gaps
- No evidence found that these products select four-character app IDs for manual typing.
