"""Drive the real mesh mcp Go SDK stdio server against isolated local and remote daemons."""
import json
from pathlib import Path
import select
import socket
import subprocess
import sys
import tempfile

from terminal_window import Fixture, eventually, require


class MCPFixture(Fixture):
    def __init__(self, binary, root):
        super().__init__(binary, root)
        self.environment["SHELL"] = "/bin/bash" if Path("/bin/bash").exists() else "/bin/sh"

    def request_worker_kill(self, connections, socket_path, deadline):
        res_path = socket_path.parent / ".reservation"
        if not res_path.exists():
            return super().request_worker_kill(connections, socket_path, deadline)
        ref = json.loads(res_path.read_text())
        if ref.get("purpose") != "pipe-execution":
            return super().request_worker_kill(connections, socket_path, deadline)
        conn = connections.enter_context(socket.socket(socket.AF_UNIX))
        conn.settimeout(deadline.remaining(1, "connect the pipe teardown"))
        try:
            conn.connect(str(socket_path))
        except (ConnectionRefusedError, FileNotFoundError):
            return None
        raw = json.dumps({
            "type": "execution.kill",
            "requestId": "teardown",
            "sessionId": ref["id"],
            "instance": ref["instance"],
        }).encode()
        conn.sendall(b"\x01" + len(raw).to_bytes(4, "big") + raw)
        return conn


PROTO = "2025-11-25"


class MCPClient:
    def __init__(self, binary, env, args=()):
        self.binary = binary
        self.env = env
        self.proc = subprocess.Popen(
            [binary, "mcp", *args],
            env=env,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        self.next_id = 1
        init_id = self.request("initialize", {
            "protocolVersion": PROTO,
            "capabilities": {},
            "clientInfo": {"name": "mesh-integration", "version": "1.0"},
        })
        reply = self.read_message()
        require(reply.get("id") == init_id and "result" in reply, f"initialize failed: {reply}")
        self.send_raw({"jsonrpc": "2.0", "method": "notifications/initialized"})

    def send_raw(self, obj):
        line = (json.dumps(obj, separators=(",", ":")) + "\n").encode("utf-8")
        self.proc.stdin.write(line)
        self.proc.stdin.flush()

    def request(self, method, params=None, req_id=None):
        if req_id is None:
            req_id = self.next_id
            self.next_id += 1
        msg = {"jsonrpc": "2.0", "id": req_id, "method": method}
        if params is not None:
            msg["params"] = params
        self.send_raw(msg)
        return req_id

    def read_message(self, timeout=15.0):
        ready, _, _ = select.select([self.proc.stdout], [], [], timeout)
        require(bool(ready), f"timed out waiting for MCP stdout message after {timeout}s")
        line = self.proc.stdout.readline()
        require(bool(line), "MCP server closed stdout unexpectedly")
        return json.loads(line.decode("utf-8"))

    def call_tool(self, name, arguments=None, timeout=15.0):
        req_id = self.request("tools/call", {"name": name, "arguments": arguments or {}})
        while True:
            msg = self.read_message(timeout=timeout)
            if "method" in msg:
                continue
            require(msg.get("id") == req_id, f"unexpected reply ID: {msg}")
            return msg

    def close_eof(self, timeout=5.0):
        if self.proc.stdin and not self.proc.stdin.closed:
            self.proc.stdin.close()
        rc = self.proc.wait(timeout=timeout)
        stderr = self.proc.stderr.read().decode("utf-8", errors="replace")
        return rc, stderr

    def terminate(self):
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait(timeout=5)


def run_cli(binary, env, *args):
    res = subprocess.run(
        [binary, *args],
        env=env,
        stdin=subprocess.DEVNULL,
        capture_output=True,
        text=True,
        timeout=15,
        check=False,
    )
    return res.returncode, res.stdout, res.stderr


def run_cli_json(binary, env, *args):
    argv = list(args)
    if "--" in argv:
        idx = argv.index("--")
        argv.insert(idx, "--json")
    else:
        argv.append("--json")
    rc, stdout, stderr = run_cli(binary, env, *argv)
    require(rc == 0, f"mesh {args} exited {rc}: stdout={stdout!r} stderr={stderr!r}")
    env_doc = json.loads(stdout)
    require(env_doc.get("status") == "ok", f"mesh {args} not ok: {env_doc}")
    return env_doc["data"]


def tool_data(reply):
    require("result" in reply, f"expected result, got {reply}")
    res = reply["result"]
    require("structuredContent" in res, f"missing structuredContent: {res}")
    return res["structuredContent"]


def require_tool_error(reply, expected_code):
    require("result" in reply, f"expected tool error result, got {reply}")
    res = reply["result"]
    require(res.get("isError") is True, f"expected isError=true, got {res}")
    env = res["structuredContent"]
    codes = [e["code"] for e in env.get("errors", [])]
    require(expected_code in codes, f"expected error code {expected_code}, got {codes} ({env})")
    return env


def page_jobs(client, context_handle, limit=2):
    jobs = []
    cursor = None
    for _ in range(20):
        args = {"context": context_handle, "all": True, "limit": limit}
        if cursor:
            args["page"] = cursor
        reply = client.call_tool("mesh_jobs", args)
        require(not reply["result"].get("isError"), f"mesh_jobs failed: {reply}")
        data = tool_data(reply)["data"]
        jobs.extend(data["jobs"])
        cursor = data.get("nextPage")
        if not cursor:
            return jobs
    raise AssertionError("mesh_jobs pagination exceeded 20 pages")


def main():
    binary = sys.argv[1]
    with tempfile.TemporaryDirectory(prefix="mcp-") as root:
        fixture = MCPFixture(binary, root)
        try:
            fixture.start_remote()
            remote_id = fixture.remote_id
            work = Path(root) / "work"
            work.mkdir()

            # Retired flags and modes fail cleanly with exit 2 and empty stdout.
            for bad in (
                ("mcp", "--http", "127.0.0.1:0"),
                ("mcp", "--profile", "dev"),
                ("mcp", "connect", "local/svc"),
                ("mcp", "ls"),
                ("mcp", "--privacy"),
            ):
                rc, out, err = run_cli(binary, fixture.environment, *bad)
                require(rc == 2 and out == "" and bool(err), f"{bad}: rc={rc} out={out!r} err={err!r}")

            run_cli_json(binary, fixture.environment, "mcp", "identity", "create", "alice")
            run_cli_json(binary, fixture.environment, "mcp", "identity", "create", "bob")
            ctx_a = run_cli_json(
                binary, fixture.environment,
                "context", "open", "--host", remote_id, "--identity", "alice",
                "--request-key", "ctx-a", "--cwd", str(work), "--shell", "sh",
            )["handle"]
            ctx_b = run_cli_json(
                binary, fixture.environment,
                "context", "open", "--host", remote_id, "--identity", "alice",
                "--request-key", "ctx-b", "--cwd", str(work), "--shell", "sh",
            )["handle"]

            # Seed 3 keyed jobs in ctx_a and 1 in ctx_b using existing agent controls.
            expected_ids = set()
            for idx in range(3):
                rec = run_cli_json(
                    binary, fixture.environment,
                    "session", "create", "--host", remote_id, "--identity", "alice",
                    "--context", ctx_a, "--request-key", f"job-{idx}", "--kind", "pipe",
                    "--cwd", str(work), "--", "/bin/sh", "-c", f"echo hi-{idx}",
                )
                expected_ids.add(rec["sessionId"])
                run_cli_json(
                    binary, fixture.environment,
                    "session", "wait", "--host", remote_id, "--identity", "alice",
                    "--context", ctx_a, "--instance", rec["instance"], rec["sessionId"],
                )
            other = run_cli_json(
                binary, fixture.environment,
                "session", "create", "--host", remote_id, "--identity", "alice",
                "--context", ctx_b, "--request-key", "job-other", "--kind", "pipe",
                "--cwd", str(work), "--", "/bin/sh", "-c", "echo other",
            )
            run_cli_json(
                binary, fixture.environment,
                "session", "wait", "--host", remote_id, "--identity", "alice",
                "--context", ctx_b, "--instance", other["instance"], other["sessionId"],
            )

            # Drive the real stdio server with alice's identity.
            client = MCPClient(binary, fixture.environment, args=("--identity", "alice"))
            try:
                list_id = client.request("tools/list")
                listed = client.read_message()
                require(listed.get("id") == list_id and "result" in listed, f"tools/list failed: {listed}")
                names = sorted(t["name"] for t in listed["result"]["tools"])
                require(names == ["mesh_hosts", "mesh_jobs", "mesh_run", "mesh_sessions"], f"unexpected tools: {names}")

                # Malformed calls: retired tool and injected credential argument.
                retired = client.call_tool("mesh_exec", {})
                require("error" in retired, f"expected protocol error for retired tool: {retired}")
                injected = client.call_tool("mesh_run", {"context": ctx_a, "command": "true", "identity": "bob"})
                require(injected.get("result", {}).get("isError") is True or "error" in injected,
                        f"expected error for credential arg: {injected}")

                # Discovery tools.
                hosts = client.call_tool("mesh_hosts", {})
                require(not hosts["result"].get("isError"), f"mesh_hosts failed: {hosts}")
                sessions = client.call_tool("mesh_sessions", {"host": remote_id, "all": True})
                require(not sessions["result"].get("isError"), f"mesh_sessions failed: {sessions}")

                # Contextual job pagination.
                paged = page_jobs(client, ctx_a, limit=2)
                got_ids = {j["sessionId"] for j in paged}
                require(got_ids == expected_ids and len(paged) == 3, f"paged jobs mismatch: {paged}")
                require(all(j["contextId"] == ctx_a for j in paged), f"context mismatch: {paged}")

                # Identity isolation: bob cannot use alice's context.
                bob = MCPClient(binary, fixture.environment, args=("--identity", "bob"))
                try:
                    require_tool_error(bob.call_tool("mesh_run", {"context": ctx_a, "command": "true"}), "context.not_found")
                finally:
                    bob.close_eof()

                # Revoking device grant denies subsequent remote calls on the live server.
                remote_env = fixture.environment | {
                    "MESH_STATE_DIR": str(fixture.remote),
                    "MESH_CONFIG_DIR": str(fixture.root / "remote-config"),
                }
                local_id = json.loads(subprocess.run(
                    [binary, "device", "identity", "--json"], env=fixture.environment,
                    capture_output=True, text=True, check=True, timeout=15,
                ).stdout)["id"]
                subprocess.run(
                    [binary, "device", "revoke", "--", local_id], env=remote_env,
                    capture_output=True, check=True, timeout=15,
                )

                def revoked():
                    reply = client.call_tool("mesh_jobs", {"context": ctx_a})
                    return reply.get("result", {}).get("isError") is True

                eventually(revoked, "revoked remote device grant was not enforced")
            finally:
                rc, stderr = client.close_eof()
                require(rc == 0, f"mesh mcp exited {rc} on EOF: {stderr!r}")
        finally:
            fixture.close()
    print("PASS: Go SDK stdio MCP server handles handshake, pagination, isolation, revocation, and EOF")


if __name__ == "__main__":
    main()
