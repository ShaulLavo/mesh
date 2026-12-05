#!/usr/bin/env python3
"""Exercise one quota cache with two real daemons and an open dashboard."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile

from fleet_sharing import Device
from isolation import check_environment, termination_cleanup
from terminal_window import Terminal, eventually, require

HANG_SECONDS = 15


def write_private(path, value):
    path.write_text(json.dumps(value))
    path.chmod(0o600)


def write_claude_cache(path, used):
    now = datetime.now(timezone.utc)
    reset = (now + timedelta(hours=2)).isoformat(timespec="seconds").replace("+00:00", "Z")
    write_private(path, {
        "oauthAccount": {"accountUuid": "fixture-private-account", "organizationType": "claude_pro"},
        "cachedUsageUtilization": {
            "accountUuid": "fixture-private-account",
            "fetchedAtMs": int(now.timestamp() * 1000),
            "utilization": {"five_hour": {"utilization": used, "resets_at": reset}},
        },
    })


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
        lines = json.loads(frame)
        return any("Claude" in line for line in lines) and any("5-hour" in line and used in line for line in lines)
    eventually(found, "remote dashboard did not show the shared Claude bucket", timeout=HANG_SECONDS)
    os.kill(terminal.pid, signal.SIGTERM)
    terminal.expect_exit(HANG_SECONDS)


def exercise(collector, viewer, screen):
    source = collector.root / ".claude.json"
    write_claude_cache(source, 22)
    write_private(collector.config / "usage.json", {"claudeCache": str(source)})
    collector.save_connections()
    connect_to(viewer, collector)
    collector.start()
    viewer.start()
    denied = viewer.command("usage", "--json", success=False)
    cache = collector.local / "usage-cache.json"
    require(denied.returncode != 0 and not cache.exists(), "unapproved Mesh device triggered quota collection")
    collector.approve(viewer)
    with ThreadPoolExecutor(max_workers=2) as pool:
        local = pool.submit(report, collector)
        remote = pool.submit(report, viewer)
        first, second = local.result(), remote.result()
    require(first["collectorId"] == collector.id and same_report(first, second),
            "remote and local quota reports differ")
    require(first["accounts"][0]["windows"][0]["usedPercent"] == 22, "known quota did not reach CLI")
    require("fixture-private-account" not in json.dumps(first), "private provider account reached report")
    display_usage(viewer, screen, "22%")
    require(same_report(first, report(viewer)), "a warm view changed the underlying report")
    collector.stop_daemon()
    collector.start()
    require(same_report(first, report(viewer)), "daemon restart lost the report or repeated a warm attempt")
    collector.stop_daemon()
    age_cached_attempt(collector)
    write_claude_cache(source, 34)
    collector.start()
    display_usage(viewer, screen, "34%")
    refreshed = report(viewer)
    require(refreshed["accounts"][0]["windows"][0]["usedPercent"] == 34,
            "dashboard refresh did not settle to the latest quota")
    require(same_report(refreshed, report(collector)), "reading the settled report started another attempt")


def age_cached_attempt(collector):
    path = collector.local / "usage-cache.json"
    cache = json.loads(path.read_bytes())
    entry = cache["entries"]["claude-local"]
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
        exercise(collector, viewer, screen)
    print("PASS: local CLI, pinned remote CLI, and dashboard share the daemon usage cache")


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
