#!/usr/bin/env python3
"""Exercise local dashboard configuration changes in a running renderer."""

from contextlib import ExitStack, contextmanager
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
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

DASHBOARD_HANG_SECONDS = 120


@contextmanager
def feed_server():
    class Feed(BaseHTTPRequestHandler):
        def do_GET(self):
            label = "Fixture Alpha" if self.path == "/a" else "Fixture Beta"
            body = json.dumps({
                "schemaVersion": 1, "generatedAt": "2026-11-01T00:00:00Z",
                "accounts": [{"id": label, "provider": "fixture", "label": label,
                              "plan": "test", "checkedAt": None, "lastSeenAt": None,
                              "state": "no-data", "source": "proxy-state",
                              "routing": {"mode": "single", "active": None,
                                          "lastServedAt": None}, "windows": [],
                              "cooldown": None}],
            }).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *_arguments):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Feed)
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    try:
        yield f"http://127.0.0.1:{server.server_port}"
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=3)
        require(not thread.is_alive(), "fixture feed server did not join")


def set_feed(device, url):
    path = device.config / "hosts.json"
    document = json.loads(path.read_text())
    document["dashboard"] = {"theme": "rose-pine", "usageFeedURL": url}
    path.write_text(json.dumps(document))


def displayed(terminal, screen, word, absent=None):
    def match():
        output = terminal.drain()
        frame = subprocess.check_output([screen, "160", "48"], input=output, timeout=DASHBOARD_HANG_SECONDS)
        return word.encode() in frame and (absent is None or absent.encode() not in frame)
    try:
        expectation = f"dashboard did not display {word!r}"
        if absent is not None:
            expectation += f" without {absent!r}"
        return eventually(match, expectation, timeout=DASHBOARD_HANG_SECONDS)
    except RuntimeError as error:
        frame = subprocess.check_output([screen, "160", "48"], input=terminal.drain(), timeout=DASHBOARD_HANG_SECONDS)
        raise RuntimeError(f"{error}; fixture frame: {frame.decode()}") from error


def renderer_controls(device, feed, screen):
    set_feed(device, "")
    terminal = Terminal([device.binary, "dashboard", "--wall"],
                        dict(device.environment, TERM="xterm-256color"), device.root)
    device.terminals.append(terminal)
    terminal.resize(160, 48)
    displayed(terminal, screen, "Hosts")
    set_feed(device, feed + "/a")
    displayed(terminal, screen, "Fixture Alpha")
    set_feed(device, feed + "/b")
    displayed(terminal, screen, "Fixture Beta", "Fixture Alpha")
    path = device.config / "hosts.json"
    valid = path.read_bytes()
    path.write_text('{"version":1,"hosts":[],"unexpected":true}')
    displayed(terminal, screen, "unavailable", "Fixture Beta")
    path.write_bytes(valid)
    displayed(terminal, screen, "Fixture Beta")
    set_feed(device, "")
    displayed(terminal, screen, "Hosts", "Fixture Beta")
    os.kill(terminal.pid, signal.SIGTERM)
    terminal.expect_exit(DASHBOARD_HANG_SECONDS)


def main(binary, screen):
    check_environment()
    with termination_cleanup(), ExitStack() as cleanup:
        root = Path(cleanup.enter_context(tempfile.TemporaryDirectory(prefix="cf-")))
        device = Device(binary, root, "dashboard-config")
        cleanup.callback(device.close)
        device.save_connections()
        device.start()
        with feed_server() as feed:
            renderer_controls(device, feed, screen)
    print("PASS: running dashboard follows local feed changes and clears stale renderer state")


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
