#!/usr/bin/env python3
"""Exercise one quota cache with two real daemons and an open dashboard."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import shlex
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
    def matches(lines):
        return any("Claude" in line for line in lines) and any("5-hour" in line and used in line for line in lines)
    display_panel(device, screen, matches, "Claude usage")


def display_panel(device, screen, matches, expected):
    terminal = Terminal([device.binary, "dashboard", "--wall"],
                        dict(device.environment, TERM="xterm-256color"), device.root)
    device.terminals.append(terminal)
    terminal.resize(160, 48)

    def found():
        raw = terminal.drain()
        frame = subprocess.check_output([screen, "160", "48"], input=raw, timeout=HANG_SECONDS)
        lines = json.loads(frame)
        return matches(lines)
    eventually(found, "remote dashboard did not show " + expected, timeout=HANG_SECONDS)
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


def age_cached_attempt(collector, source="claude-local", minimum=3):
    path = collector.local / "usage-cache.json"
    cache = json.loads(path.read_bytes())
    entry = cache["entries"][source]
    past = datetime.now(timezone.utc) - timedelta(minutes=minimum + 1)
    entry["attempt"] = past.isoformat(timespec="seconds").replace("+00:00", "Z")
    entry["retryAt"] = (past + timedelta(minutes=minimum)).isoformat(timespec="seconds").replace("+00:00", "Z")
    write_private(path, cache)


def probe_fixture(collector):
    executable = collector.root / "fixture-agy"
    requests = collector.root / "agy-attempts"
    login_required = collector.root / "agy-needs-login"
    payload = json.dumps({"status": "SUCCESS", "command": {"name": "usage", "data": {"groups": [{
        "buckets": [{"id": key, "remaining_fraction": fraction} for key, fraction in
                    (("gemini-5h", .8), ("gemini-weekly", .7), ("3p-5h", .6), ("3p-weekly", .5))]
    }]}}})
    executable.write_text(
        "#!/bin/sh\n"
        'test "$#" -eq 2 && test "$1" = usage && test "$2" = --json || exit 13\n'
        "printf '%s\\n' attempt >> " + shlex.quote(str(requests)) + "\n"
        "if test -f " + shlex.quote(str(login_required)) + "; then\n"
        "  printf '%s\\n' 'You are currently not signed in' >&2\n"
        "  exit 9\n"
        "fi\n"
        "printf '%s\\n' " + shlex.quote(payload) + "\n")
    executable.chmod(0o700)
    return executable, requests, login_required


def antigravity_row(usage):
    return next(row for row in usage["accounts"] if row["provider"] == "antigravity")


def antigravity_source(usage):
    return next(source for source in usage["sources"] if source["id"] == "antigravity-cli")


def exercise_antigravity(collector, viewer, screen):
    collector.stop_daemon()
    executable, requests, login_required = probe_fixture(collector)
    write_private(collector.config / "usage.json",
                  {"antigravityCLI": str(executable), "claudeCache": str(collector.root / ".claude.json")})
    collector.start()
    require(not requests.exists(), "daemon startup ran the provider CLI")
    usage = report(viewer)
    row = antigravity_row(usage)
    require(len(row["windows"]) == 4 and antigravity_source(usage)["status"] == "available",
            "pinned reader did not see all four quota buckets")
    display_panel(viewer, screen, lambda lines: all(any(label in line for line in lines) for label in
                  ("5h Gemini", "Week Gemini", "5h third-party", "Week third-party")), "Antigravity windows")
    require(requests.read_text().splitlines() == ["attempt"], "warm viewers restarted the provider CLI")

    collector.stop_daemon()
    seed_antigravity_observation_without_floor(collector)
    login_required.touch()
    collector.start()
    stopped = report(viewer)
    require(antigravity_source(stopped)["status"] == "needs-login", "login evidence did not latch a stop")
    require(all(w["stale"] for w in antigravity_row(stopped)["windows"]), "stopped readings were shown as current")
    display_panel(viewer, screen, lambda lines: any("Needs login" in line for line in lines), "Antigravity sign-in state")
    require(requests.read_text().splitlines() == ["attempt", "attempt"], "the dashboard retried an auth stop")
    login_required.unlink()
    collector.command("usage", "rearm-antigravity")
    rearmed = report(viewer)
    require(antigravity_source(rearmed)["nextAttemptAt"] == antigravity_source(stopped)["nextAttemptAt"],
            "rearm shortened the launch floor")
    require(requests.read_text().splitlines() == ["attempt", "attempt"], "rearm started the provider CLI")


def seed_antigravity_observation_without_floor(collector):
    path = collector.local / "usage-cache.json"
    cache = json.loads(path.read_bytes())
    entry = cache["entries"]["antigravity-cli"]
    entry.pop("floor")
    entry["attempt"] = None
    entry["retryAt"] = None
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
        if sys.platform == "linux":
            exercise_antigravity(collector, viewer, screen)
    print("PASS: local CLI, pinned remote CLI, and dashboard share the daemon usage cache")


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
