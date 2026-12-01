"""Drive mesh_run through the real mesh mcp Go SDK server against local and remote daemons."""
import base64
import json
import os
from pathlib import Path
import select
import signal
import subprocess
import sys
import tempfile
import time

from mcp_native import MCPClient, MCPFixture, require_tool_error, run_cli_json, tool_data
from mesh_control import round_trip
from terminal_window import eventually, require

HANG = 30.0
MAX_OUTPUT = 262144


def call(client, name, arguments, timeout=HANG):
    req_id = client.request("tools/call", {"name": name, "arguments": arguments})
    return read_reply(client, req_id, timeout)


class Replies:
    def __init__(self, client):
        self.fd = client.proc.stdout.fileno()
        self.buffer = b""
        self.kept = {}

    def next(self, deadline):
        while b"\n" not in self.buffer:
            remaining = deadline - time.monotonic()
            require(remaining > 0, "timed out waiting for an MCP message")
            ready, _, _ = select.select([self.fd], [], [], remaining)
            if ready:
                chunk = os.read(self.fd, 1 << 16)
                require(bool(chunk), "MCP server closed stdout unexpectedly")
                self.buffer += chunk
        line, self.buffer = self.buffer.split(b"\n", 1)
        return json.loads(line)


def replies(client):
    if not hasattr(client, "replies"):
        client.replies = Replies(client)
    return client.replies


def read_reply(client, req_id, timeout=HANG):
    deadline = time.monotonic() + timeout
    reader = replies(client)
    while req_id not in reader.kept:
        msg = reader.next(deadline)
        if "id" in msg:
            reader.kept[msg["id"]] = msg
    return reader.kept.pop(req_id)


def run_data(reply, context):
    require("result" in reply and not reply["result"].get("isError"), f"{context}: mesh_run failed: {reply}")
    return tool_data(reply)["data"]


def pid_gone(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return True
    return False


def read_pid(path):
    eventually(lambda: path.exists() and path.read_text().strip().isdigit(), f"no pid written to {path}")
    return int(path.read_text().strip())


def open_context(binary, env, host_id, work, key):
    return run_cli_json(
        binary, env,
        "context", "open", "--host", host_id, "--identity", "codex",
        "--request-key", key, "--cwd", str(work), "--shell", "sh",
    )["handle"]


def exercise_results(client, handle, label):
    done = run_data(call(client, "mesh_run", {"context": handle, "command": "printf out; printf err >&2; exit 3"}), label)
    require(done["state"] == "exited" and done["termination"] == {"kind": "exit", "code": 3, "signal": None},
            f"{label}: exit result {done}")
    require(done["stdout"]["data"] == "out" and done["stderr"]["data"] == "err", f"{label}: streams {done}")
    require("job" not in done and "requestKey" not in done, f"{label}: a run must carry no handle: {done}")

    big = run_data(call(client, "mesh_run", {
        "context": handle, "command": "head -c 300000 /dev/urandom", "output_bytes": MAX_OUTPUT,
    }), label)
    stdout = big["stdout"]
    require(stdout["encoding"] == "base64" and len(base64.b64decode(stdout["data"])) == MAX_OUTPUT,
            f"{label}: binary page {stdout['encoding']} {len(stdout['data'])}")
    require(stdout["totalBytes"] == 300000 and stdout["truncated"],
            f"{label}: binary totals {stdout['totalBytes']} {stdout['truncated']}")

    reply = call(client, "mesh_run", {"context": handle, "command": "printf 'a\\033[2Jb\\007'"})
    text = reply["result"]["content"][0]["text"]
    require("\x1b" not in text and "\x07" not in text and "\\u001b" in text,
            f"{label}: control characters reached text: {text!r}")

    timed = run_data(call(client, "mesh_run", {"context": handle, "command": "exec sleep 30", "timeout_ms": 300}), label)
    require(timed["state"] == "timed_out" and timed["termination"]["kind"] == "signal"
            and timed["termination"]["signal"] == signal.SIGTERM, f"{label}: deadline {timed}")


def exercise_cancel(client, handle, work, label):
    pid_file = work / f"cancel-{label}.pid"
    req_id = client.request("tools/call", {
        "name": "mesh_run",
        "arguments": {"context": handle, "command": f"echo $$ > {pid_file}; exec sleep 30"},
    })
    pid = read_pid(pid_file)
    client.send_raw({"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": req_id}})
    eventually(lambda: pid_gone(pid), f"{label}: cancelled mesh_run did not kill process {pid}")


def exercise_eof(binary, env, handle, work):
    pid_file = work / "eof.pid"
    client = MCPClient(binary, env, args=("--identity", "codex"))
    try:
        client.request("tools/call", {
            "name": "mesh_run",
            "arguments": {"context": handle, "command": f"echo $$ > {pid_file}; exec sleep 30"},
        })
        pid = read_pid(pid_file)
        rc, stderr = client.close_eof()
        require(rc == 0, f"mesh mcp exited {rc} on EOF: {stderr!r}")
        eventually(lambda: pid_gone(pid), f"EOF did not kill in-flight mesh_run process {pid}")
    finally:
        client.terminate()


def main():
    binary = sys.argv[1]
    with tempfile.TemporaryDirectory(prefix="mcp-") as root:
        fixture = MCPFixture(binary, root)
        local_daemon = None
        try:
            fixture.start_remote()
            remote_id = fixture.remote_id
            with open(Path(root) / "local-daemon.log", "wb") as local_log:
                local_daemon = subprocess.Popen(
                    [binary, "daemon", "--tailnet-port", "0", "--ssh-port", "0"],
                    env=fixture.environment, stdin=subprocess.DEVNULL, stdout=local_log, stderr=subprocess.STDOUT,
                )
            local_sock = Path(fixture.environment["MESH_STATE_DIR"]) / "daemon.sock"
            eventually(local_sock.exists, "local daemon did not create daemon.sock")
            local_info = round_trip(str(local_sock), {"type": "host.info", "requestId": "local-info"})
            local_id = local_info["host"]["id"]

            run_cli_json(binary, fixture.environment, "mcp", "identity", "create", "codex")
            work = Path(root) / "work"
            work.mkdir()
            local_ctx = open_context(binary, fixture.environment, local_id, work, "local-run-ctx")
            remote_ctx = open_context(binary, fixture.environment, remote_id, work, "remote-run-ctx")

            client = MCPClient(binary, fixture.environment, args=("--identity", "codex"))
            try:
                exercise_results(client, local_ctx, "local")
                exercise_results(client, remote_ctx, "remote")
                exercise_cancel(client, local_ctx, work, "local")
                exercise_cancel(client, remote_ctx, work, "remote")

                # Without --identity, mesh_run fails with usage.invalid.
                anon = MCPClient(binary, fixture.environment)
                try:
                    require_tool_error(anon.call_tool("mesh_run", {"context": local_ctx, "command": "true"}), "usage.invalid")
                finally:
                    anon.close_eof()
            finally:
                rc, stderr = client.close_eof()
                require(rc == 0, f"mesh mcp exited {rc}: {stderr!r}")

            exercise_eof(binary, fixture.environment, remote_ctx, work)
        finally:
            if local_daemon is not None:
                local_daemon.terminate()
                try:
                    local_daemon.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    local_daemon.kill()
                    local_daemon.wait(timeout=5)
            fixture.close()
    print("PASS: mesh_run bounds output, enforces timeout/cancel/EOF, and runs local and remote")


if __name__ == "__main__":
    main()
