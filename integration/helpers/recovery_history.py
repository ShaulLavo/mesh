#!/usr/bin/env python3
"""Explicit command recipes and previous attempts remain usable after exits."""

import json
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
from terminal_window import run_outside_containing_session, Fixture, Terminal, PROMPT, eventually, require


def run(fixture, *args, cwd=None):
    result = subprocess.run([fixture.binary, *args], env=fixture.environment, cwd=cwd or fixture.root,
                            input=b"", stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=8)
    require(result.returncode == 0, f"{args} failed: {result.stderr!r} {result.stdout!r}")
    return result


def completed_metadata(path):
    metadata = json.loads(path.read_text())
    return metadata if metadata.get("state") == "exited" else None


def exercise(fixture):
    project = fixture.root / "deleted project"
    project.mkdir()
    run(fixture, "local", "--raw", "--", "/bin/sh", "-c", "printf 'completed-output\\n'", cwd=project)
    paths = list((fixture.local / "s").glob("*/meta.json"))
    require(len(paths) == 1, "fixture did not create exactly one completed session")
    source = eventually(lambda: completed_metadata(paths[0]), "completed program was not recorded as exited")
    session_id = source["id"]
    # A completed command is never resumed by a window's detached-only claim.
    window = fixture.window(take=True)
    window.expect(PROMPT)
    unrelated_id, _ = fixture.shell_identity(window)
    require(unrelated_id != session_id, "--take restarted completed work")
    window.send(b"\x1d")
    window.expect_exit()
    argument = "literal space ' $(touch should-not-exist)"
    run(fixture, "recovery-command", session_id, "--", "/bin/sh", "-c", "printf 'recipe:%s\\n' \"$1\"", "--", argument, cwd=project)
    result = run(fixture, "recover", session_id, "--command", "--raw")
    require(("recipe:" + argument).encode() in result.stdout, "restart recipe changed literal argv")
    require(not (project / "should-not-exist").exists(), "recipe was reconstructed through a shell")
    link = json.loads((fixture.local / "s" / session_id / "recovery-intent.json").read_text())
    replacement_id = link["launch"]["ID"]
    replacement = eventually(lambda: completed_metadata(fixture.local / "s" / replacement_id / "meta.json"),
                             "completed replacement was not recorded as exited")
    require(replacement.get("recoveredFrom") == session_id, "recipe replacement lost its source")
    require((fixture.local / "s" / session_id).exists(), "recipe deleted the previous attempt")
    run(fixture, "recovery-command", replacement_id, "--", "/bin/echo", "must-not-run", cwd=project)
    run(fixture, "recovery-command", replacement_id, "--clear")
    override = json.loads((fixture.local / "s" / replacement_id / "recovery-command.json").read_text())
    require(override.get("command") is None, "--clear retained the explicit recipe")
    project.rmdir()
    failed = subprocess.run([fixture.binary, "recover", replacement_id, "--command", "--raw"],
                            env=fixture.environment, input=b"", capture_output=True, timeout=5)
    require(failed.returncode != 0, "explicit command ran from a different directory")
    restored = Terminal([fixture.binary, "recover", replacement_id, "--shell"], fixture.environment, fixture.root)
    fixture.terminals.append(restored)
    restored.expect("Saved directory")
    restored.expect(PROMPT)
    current_id, _ = fixture.shell_identity(restored)
    require(fixture.metadata(current_id)["cwd"] == str(fixture.root), "missing directory did not use nearest existing parent")
    fixture.start_local_daemon()
    require(session_id in fixture.daemon_listing(), "daemon did not adopt the source before offline removal")
    fixture.stop_daemon()
    run(fixture, "rm", session_id)
    source_directory = fixture.local / "s" / session_id
    require((source_directory / ".forgotten").exists(), "offline removal did not leave a retirement marker")
    require(session_id not in fixture.local_listing(), "offline removal remained visible in ls")
    fixture.start_local_daemon()
    eventually(lambda: not source_directory.exists(), "reconciliation retained explicitly forgotten source data")
    require(session_id not in fixture.daemon_listing(), "reconciliation retained the forgotten catalog row")
    require((fixture.local / "s" / current_id).exists(), "forgetting a previous attempt deleted current work")
    print("PASS: explicit recovery recipes, history, directory fallback and forgetting")


def recover_command(fixture, session_id):
    terminal = Terminal([fixture.binary, "recover", session_id, "--command"], fixture.environment, fixture.root)
    fixture.terminals.append(terminal)
    terminal.expect(PROMPT)
    return (terminal, *fixture.shell_identity(terminal))


def interrupt(fixture, terminal, session_id, pid):
    # A client that attached through the daemon outlives its worker, so detach first.
    terminal.send(b"\x1d")
    terminal.expect_exit()
    fixture.kill_worker(session_id, pid)
    eventually(lambda: any(session_id in line and "interrupted" in line for line in
                           fixture.local_listing().splitlines()), "killed worker was not reported as interrupted")


def forgotten_middle_attempt(fixture):
    """A source never starts its command beside a later attempt that still runs."""
    terminal = fixture.seed_session(fixture.root)
    source, pid = fixture.shell_identity(terminal)
    interrupt(fixture, terminal, source, pid)
    terminal, middle, pid = recover_command(fixture, source)
    interrupt(fixture, terminal, middle, pid)
    terminal, latest, pid = recover_command(fixture, middle)
    require(len({source, middle, latest}) == 3, "each interruption did not get its own attempt")
    terminal.send(b"\x1d")
    terminal.expect_exit()
    run(fixture, "rm", middle)
    before = {path.name for path in (fixture.local / "s").iterdir()}
    require(middle not in before, "online removal kept the middle attempt")
    terminal, reached, reached_pid = recover_command(fixture, source)
    require((reached, reached_pid) == (latest, pid), "recovery started a second copy beside the live attempt")
    require({path.name for path in (fixture.local / "s").iterdir()} == before, "recovery reserved another attempt")
    terminal.send(b"exit\n")
    terminal.expect_exit()
    eventually(lambda: fixture.metadata(latest)["state"] == "exited", "the latest attempt was not recorded as exited")
    run(fixture, "rm", latest)
    _, fresh, _ = recover_command(fixture, source)
    require(fresh not in (middle, latest), "recovery reused a forgotten attempt")
    print("PASS: forgetting a middle attempt keeps one running copy and one way back")


def older_chain(fixture):
    """Both ends of a chain without lineage files lead to one copy, even after a crash."""
    terminal = fixture.seed_session(fixture.root)
    source, pid = fixture.shell_identity(terminal)
    interrupt(fixture, terminal, source, pid)
    terminal, middle, pid = recover_command(fixture, source)
    interrupt(fixture, terminal, middle, pid)
    terminal, latest, pid = recover_command(fixture, middle)
    interrupt(fixture, terminal, latest, pid)
    for session_id in (middle, latest):
        # A Mesh that did not keep the lineage left everything else the same.
        (fixture.local / "s" / session_id / "recovery-lineage.json").unlink(missing_ok=True)
    run(fixture, "rm", middle)
    first, reached, reached_pid = recover_command(fixture, source)
    first.send(b"\x1d")
    first.expect_exit()
    second, other, other_pid = recover_command(fixture, latest)
    require((reached, reached_pid) == (other, other_pid), "both ends of an older chain started their own copy")
    require(fixture.metadata(reached)["recoveredFrom"] == latest, "recovery did not continue the latest attempt")
    second.send(b"exit\n")
    second.expect_exit()
    print("PASS: both ends of an older chain lead to one running copy")


def main():
    with tempfile.TemporaryDirectory(prefix="mesh-recovery-history-") as root:
        fixture = Fixture(sys.argv[1], root)
        try:
            exercise(fixture)
            forgotten_middle_attempt(fixture)
            older_chain(fixture)
        finally:
            fixture.close()


if __name__ == "__main__":
    sys.exit(run_outside_containing_session(main))
