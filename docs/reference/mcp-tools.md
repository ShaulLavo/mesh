# Mesh MCP tools

`mesh mcp` runs one stdio MCP server built on the official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk`).

```sh
mesh mcp identity create codex
mesh mcp --identity codex
```

Without `--identity`, `mesh mcp` serves passive discovery (`mesh_hosts` and `mesh_sessions`) and refuses context-bound tools (`mesh_run` and `mesh_jobs`) with `usage.invalid`. Tool arguments never select credentials; the named local `--identity` credential is the context authority.

`stdout` carries only JSON-RPC MCP messages. Diagnostics, `--help`, and startup errors go to `stderr`, exiting with status 2 before any protocol output on invalid usage.

Each tool returns the standard Mesh agent envelope (`schemaVersion`, `operation`, `status`, `requestId`, `data`, `errors`) in `structuredContent` and a bounded summary in `content`.

| Tool | Operation | Annotations | Summary |
| --- | --- | --- | --- |
| `mesh_hosts` | `hosts.list` | read-only, idempotent | List Mesh hosts, reachability, and capabilities |
| `mesh_sessions` | `sessions.list` | read-only, idempotent | List terminal sessions on a host |
| `mesh_run` | `execution.run` | destructive, open-world | Run one bounded command in an execution context |
| `mesh_jobs` | `jobs.list` | read-only, idempotent | List execution jobs in a context with cursor pagination |

## `mesh_hosts`

List saved Mesh hosts, reachability, capabilities, and owner notes without waking machines or attaching to sessions.

- `cached` (`boolean`, optional): Read local files and cached observations without dialing hosts.
- `timeout_ms` (`integer`, optional): Hard deadline in milliseconds (`100`..`30000`, default `2000`).

## `mesh_sessions`

List terminal sessions on one Mesh host without attaching.

- `host` (`string`, required): Machine name or exact host ID returned by `mesh_hosts`.
- `all` (`boolean`, optional): Include exited and interrupted sessions.
- `detail` (`boolean`, optional): Include launch command and working directory.
- `limit` (`integer`, optional): Maximum sessions to return (`1`..`500`, default `100`).
- `page` (`string`, optional): Opaque `nextPage` cursor from this host.
- `timeout_ms` (`integer`, optional): Hard deadline in milliseconds (`100`..`60000`, default `5000`).

## `mesh_run`

Run one bounded command in an execution context (`mc1.<hostId>.<contextId>`, opened via `mesh context open`) and return exit details plus bounded stdout/stderr in one round trip. Requires `mesh mcp --identity NAME`.

Pass exactly one of `command` (shell string, refused for `shell=none`) or `argv` (direct executable array). Stdin is `/dev/null`. At `timeout_ms` (default `10000`, max `60000`), on client cancellation (`notifications/cancelled`), or on stdio EOF, the command's process group is terminated. Lost replies are never retried; the server preserves unknown outcome semantics (`transport.outcome_unknown` / `execution.outcome_unknown`).

- `context` (`string`, required): Opaque context handle (`mc1.<hostId>.<contextId>`).
- `command` (`string`, optional): Shell command string (mutually exclusive with `argv`).
- `argv` (`string[]`, optional): Direct executable arguments (mutually exclusive with `command`).
- `cwd` (`string`, optional): Working directory override (relative paths resolve against the context directory).
- `env` (`object`, optional): Per-run environment overlay (`MESH_*` reserved).
- `timeout_ms` (`integer`, optional): Command timeout in milliseconds (`100`..`60000`, default `10000`).
- `output_bytes` (`integer`, optional): Maximum captured bytes per stream (`1`..`262144`, default `16384`).

## `mesh_jobs`

List execution jobs on a host or inside an execution context with cursor pagination. Context-bound queries require `mesh mcp --identity NAME`.

- `host` (`string`, optional): Machine name or exact host ID (implied when `context` is set).
- `context` (`string`, optional): Opaque context handle (`mc1.<hostId>.<contextId>`) to filter jobs to one context.
- `all` (`boolean`, optional): Include exited and interrupted jobs.
- `limit` (`integer`, optional): Maximum jobs per page (`1`..`500`, default `100`).
- `page` (`string`, optional): Opaque `nextPage` cursor from the previous page.
- `timeout_ms` (`integer`, optional): Hard deadline in milliseconds (`100`..`60000`, default `5000`).
