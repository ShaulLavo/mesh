# Mesh MCP tools

Start the stdio MCP server with:

```sh
mesh mcp --identity NAME
```

Create an application identity once with `mesh mcp identity create NAME`, and list saved identities with `mesh mcp identity ls --json`. Without `--identity`, `mesh mcp` serves passive discovery tools (`mesh_hosts` and `mesh_sessions`) and refuses context-bound tools (`mesh_run` and `mesh_jobs`) with `usage.invalid`.

`stdout` carries only JSON-RPC MCP frames. Diagnostics, `--help`, and startup errors go to `stderr`, exiting with status 2 before any protocol output on invalid usage.

Each tool returns the standard Mesh agent envelope (`schemaVersion`, `operation`, `status`, `requestId`, `data`, `errors`) in `structuredContent` and a bounded summary in `content`. Tool arguments cannot select credentials; the server binds execution contexts to the local `--identity` credential.

| Tool | Operation | Annotations | Summary |
| --- | --- | --- | --- |
| `mesh_hosts` | `hosts.list` | read-only, idempotent | List Mesh hosts, reachability, and capabilities |
| `mesh_sessions` | `sessions.list` | read-only, idempotent | List terminal sessions on a host |
| `mesh_run` | `execution.run` | destructive, open-world | Run one bounded command in an execution context |
| `mesh_jobs` | `jobs.list` | read-only, idempotent | List execution jobs in a context with cursor pagination |

## `mesh_hosts`

List saved Mesh hosts, reachability, capabilities, and owner notes without waking machines or attaching to sessions.

Arguments:
- `cached` (`boolean`, optional): Read local files and cached observations without dialing hosts.
- `timeout_ms` (`integer`, optional): Hard deadline in milliseconds (`100`..`30000`, default `2000`).

## `mesh_sessions`

List terminal sessions on one Mesh host without attaching to them.

Arguments:
- `host` (`string`, required): Machine name or exact host ID from `mesh_hosts`.
- `all` (`boolean`, optional): Include exited and interrupted sessions.
- `detail` (`boolean`, optional): Include launch command and working directory.
- `limit` (`integer`, optional): Maximum sessions to return (`1`..`500`, default `100`).
- `page` (`string`, optional): Opaque `nextPage` cursor from this host.
- `timeout_ms` (`integer`, optional): Hard deadline in milliseconds (`100`..`60000`, default `5000`).

## `mesh_run`

Run one bounded command in an execution context and return its exit status and bounded output in one round trip. Requires `mesh mcp --identity NAME`. Pass a context handle (`mc1.<hostId>.<contextId>`) created with `mesh context open`.

Pass exactly one of `command` (shell string, refused when context shell is `none`) or `argv` (direct executable array). Stdin is `/dev/null`. Cancelling the call (`notifications/cancelled`), closing stdin, or hitting `timeout_ms` terminates the command's process group. If the reply is lost after sending, `mesh_run` does not retry and returns an unknown outcome (`transport.outcome_unknown` / `execution.outcome_unknown`).

Arguments:
- `context` (`string`, required): Opaque context handle (`mc1.<hostId>.<contextId>`).
- `command` (`string`, optional): Shell command string (mutually exclusive with `argv`).
- `argv` (`string[]`, optional): Direct executable arguments (mutually exclusive with `command`).
- `cwd` (`string`, optional): Working directory override (relative paths resolve against the context directory).
- `env` (`object`, optional): Per-run environment overlay (`MESH_*` reserved).
- `timeout_ms` (`integer`, optional): Command timeout in milliseconds (`100`..`60000`, default `10000`).
- `output_bytes` (`integer`, optional): Maximum captured bytes per stream (`1`..`262144`, default `16384`).

## `mesh_jobs`

List execution jobs on a host or inside one execution context with cursor pagination. Context-bound queries require `mesh mcp --identity NAME`.

Arguments:
- `host` (`string`, optional): Machine name or exact host ID (implied when `context` is set).
- `context` (`string`, optional): Opaque context handle (`mc1.<hostId>.<contextId>`) to filter jobs to one context.
- `all` (`boolean`, optional): Include exited and interrupted jobs.
- `limit` (`integer`, optional): Maximum jobs per page (`1`..`500`, default `100`).
- `page` (`string`, optional): Opaque `nextPage` cursor from the previous page.
- `timeout_ms` (`integer`, optional): Hard deadline in milliseconds (`100`..`60000`, default `5000`).
