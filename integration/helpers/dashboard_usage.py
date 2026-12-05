#!/usr/bin/env python3
"""Exercise one quota cache with two real daemons and an open dashboard."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import threading

from fleet_sharing import Device
from isolation import check_environment, termination_cleanup
from terminal_window import Terminal, eventually, require

HANG_SECONDS = 15


def write_private(path, value):
    path.write_text(json.dumps(value))
    path.chmod(0o600)


@contextmanager
def proxy_fixture():
    paths = []
    requested = threading.Event()
    release = threading.Event()

    class Proxy(BaseHTTPRequestHandler):
        def do_GET(self):
            paths.append(self.path)
            requested.set()
            if not release.wait(HANG_SECONDS):
                return
            observed = datetime.now(timezone.utc).isoformat(timespec="seconds").replace("+00:00", "Z")
            body = json.dumps({
                "observed_at": observed,
                "files": [{"provider": "codex", "id": "fixture-private-account",
                           "quota": {"observed_at": observed,
                                     "signals": {"x-codex-plan-type": "pro",
                                                 "x-codex-primary-used-percent": "22" if len(paths) == 1 else "34",
                                                 "x-codex-primary-window-minutes": "300"}}}],
            }).encode()
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *_args):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Proxy)
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    try:
        yield f"http://127.0.0.1:{server.server_port}", paths, requested, release
    finally:
        release.set()
        server.shutdown()
        server.server_close()
        thread.join(timeout=HANG_SECONDS)
        require(not thread.is_alive(), "fixture proxy did not stop")


def connect_to(device, collector):
    write_private(device.config / "hosts.json",
                  {"version": 1, "hosts": [collector.record()], "usageCollector": collector.id,
                   "dashboard": {"theme": "rose-pine"}})


def report(device):
    return json.loads(device.command("usage", "--json").stdout)


def same_report(left, right):
    return all(left[key] == right[key] for key in ("schemaVersion", "collectorId", "accounts", "sources"))


def display_usage(device, screen, used):
    terminal = Terminal([device.binary, "dashboard", "--wall"],
                        dict(device.environment, TERM="xterm-256color"), device.root)
    device.terminals.append(terminal)
    terminal.resize(160, 48)

    def found():
        raw = terminal.drain()
        frame = subprocess.check_output([screen, "160", "48"], input=raw, timeout=HANG_SECONDS)
        return b"Proxy account 1" in frame and b"5-hour" in frame and used.encode() in frame
    eventually(found, "remote dashboard did not show the shared Codex bucket", timeout=HANG_SECONDS)
    os.kill(terminal.pid, signal.SIGTERM)
    terminal.expect_exit(HANG_SECONDS)


def exercise(collector, viewer, proxy, screen):
    origin, paths, requested, release = proxy
    key = collector.root / "fixture-management-key"
    key.write_text("local-fixture-secret")
    key.chmod(0o600)
    write_private(collector.config / "usage.json", {"codexProxy": {"origin": origin, "keyFile": str(key)}})
    collector.save_connections()
    connect_to(viewer, collector)
    collector.start()
    viewer.start()
    denied = viewer.command("usage", "--json", success=False)
    require(denied.returncode != 0 and not paths, "unapproved Mesh device triggered quota collection")
    collector.approve(viewer)
    with ThreadPoolExecutor(max_workers=2) as pool:
        local = pool.submit(report, collector)
        remote = pool.submit(report, viewer)
        require(requested.wait(HANG_SECONDS), "no authorized reader reached the configured source")
        release.set()
        first, second = local.result(), remote.result()
    require(first["collectorId"] == collector.id and same_report(first, second),
            "remote and local quota reports differ")
    require(first["accounts"][0]["windows"][0]["usedPercent"] == 22, "known quota did not reach CLI")
    require("fixture-private-account" not in json.dumps(first) and "local-fixture-secret" not in json.dumps(first),
            "private provider data reached report")
    display_usage(viewer, screen, "22%")
    require(same_report(first, report(viewer)), "a warm view changed the underlying report")
    require(paths == ["/v0/management/auth-files"], "viewers made multiple or unsupported source requests")
    collector.stop_daemon()
    collector.start()
    require(same_report(first, report(viewer)), "daemon restart lost the report")
    require(len(paths) == 1, "daemon restart repeated a warm request")
    collector.stop_daemon()
    age_cached_attempt(collector)
    collector.start()
    display_usage(viewer, screen, "34%")
    refreshed = report(viewer)
    require(refreshed["accounts"][0]["windows"][0]["usedPercent"] == 34,
            "dashboard refresh did not settle to the latest quota")
    require(len(paths) == 2, "reading the settled report made another provider request")


def age_cached_attempt(collector):
    path = collector.local / "usage-cache.json"
    cache = json.loads(path.read_bytes())
    entry = cache["entries"]["codex-proxy"]
    past = datetime.now(timezone.utc) - timedelta(minutes=4)
    entry["attempt"] = past.isoformat(timespec="seconds").replace("+00:00", "Z")
    entry["retryAt"] = (past + timedelta(minutes=3)).isoformat(timespec="seconds").replace("+00:00", "Z")
    write_private(path, cache)


def main(binary, screen):
    check_environment()
    with termination_cleanup(), ExitStack() as cleanup:
        root = Path(cleanup.enter_context(tempfile.TemporaryDirectory(prefix="us-")))
        (root / "pc").mkdir()
        (root / "pi").mkdir()
        collector = Device(binary, root / "pc", "usage-collector")
        cleanup.callback(collector.close)
        viewer = Device(binary, root / "pi", "usage-viewer")
        cleanup.callback(viewer.close)
        proxy = cleanup.enter_context(proxy_fixture())
        exercise(collector, viewer, proxy, screen)
    print("PASS: local CLI, pinned remote CLI, and dashboard share the daemon usage cache")


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
