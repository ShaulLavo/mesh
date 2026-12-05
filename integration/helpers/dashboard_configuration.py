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
    counts = {}
    counter_lock = threading.Lock()
    switching = threading.Event()
    hold = threading.Event()
    fetching = threading.Event()
    release = threading.Event()

    class Feed(BaseHTTPRequestHandler):
        def do_GET(self):
            with counter_lock:
                count = counts.get(self.path, 0) + 1
                counts[self.path] = count
            if self.path == "/a":
                fetching.set()
                if not release.wait(DASHBOARD_HANG_SECONDS):
                    return
            if self.path == "/pending" and count == 1:
                switching.set()
                hold.wait(DASHBOARD_HANG_SECONDS)
                return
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
        yield f"http://127.0.0.1:{server.server_port}", counts, fetching, release, switching
    finally:
        hold.set()
        release.set()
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


def read_usage(device):
    return json.loads(subprocess.check_output([device.binary, "usage", "--json"],
                                              env=device.environment, timeout=DASHBOARD_HANG_SECONDS))


def shared_usage(device, terminal, screen, counts, fetching, release):
    require(fetching.wait(DASHBOARD_HANG_SECONDS), "dashboard never requested the feed")
    with subprocess.Popen([device.binary, "usage", "--json"], env=device.environment,
                          stdout=subprocess.PIPE) as command:
        release.set()
        try:
            output, _ = command.communicate(timeout=DASHBOARD_HANG_SECONDS)
        except subprocess.TimeoutExpired:
            command.kill()
            command.communicate()
            raise
        require(command.returncode == 0, "usage command failed")
    report = json.loads(output)
    require(report["sources"][0]["status"] == "available", "usage command did not get feed")
    require(report["snapshot"]["accounts"][0]["label"] == "Fixture Alpha", "usage command missed dashboard account")
    displayed(terminal, screen, "Fixture Alpha")
    require(read_usage(device) == report, "warm CLI read changed observation or attempt times")
    require(counts["/a"] == 1, "CLI and dashboard made separate upstream requests")


def renderer_controls(device, feed, screen):
    url, counts, fetching, release, switching = feed
    set_feed(device, "")
    terminal = Terminal([device.binary, "dashboard", "--wall"],
                        dict(device.environment, TERM="xterm-256color"), device.root)
    device.terminals.append(terminal)
    terminal.resize(160, 48)
    displayed(terminal, screen, "Hosts")
    set_feed(device, url + "/a")
    shared_usage(device, terminal, screen, counts, fetching, release)
    set_feed(device, url + "/pending")
    require(switching.wait(DASHBOARD_HANG_SECONDS), "dashboard did not start the replacement request")
    set_feed(device, url + "/b")
    displayed(terminal, screen, "Fixture Beta", "Fixture Alpha")
    set_feed(device, url + "/pending")
    recovered = read_usage(device)
    require(recovered["sources"][0]["status"] == "available" and counts["/pending"] == 2,
            "cancelling the dashboard poisoned the shared feed cache")
    set_feed(device, url + "/b")
    path = device.config / "hosts.json"
    valid = path.read_bytes()
    path.write_text('{"version":1,"hosts":[],"unexpected":true}')
    displayed(terminal, screen, "unavailable", "Fixture Beta")
    path.write_bytes(valid)
    displayed(terminal, screen, "Fixture Beta")
    set_feed(device, "")
    displayed(terminal, screen, "Hosts", "Fixture Beta")
    report = read_usage(device)
    require(report["snapshot"] is None and report["sources"][0]["status"] == "disabled",
            "usage command kept findings after the feed was disabled")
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
    print("PASS: dashboard and usage command share one cache across feed changes")


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
