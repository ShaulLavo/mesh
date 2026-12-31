#!/usr/bin/env python3
"""Cheap partition, protocol, process-cleanup and actual Go test-binary controls."""
import asyncio
from collections import Counter
import contextlib
import io
import json
import os
from pathlib import Path
import signal
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import AsyncMock, call, patch

from fixtures import installed_clock, installed_native, native_services
import native_socket_runner as runner


class PartitionTest(unittest.TestCase):
    def test_every_current_and_future_entry_is_selected_once(self):
        names = [f"TestFuture{index}" for index in range(103)] + ["ExampleSocket", "FuzzSocket"]
        groups = runner.partition(names, 4)
        self.assertEqual(Counter(name for group in groups for name in group), Counter(names))
        self.assertEqual(groups, runner.partition(list(reversed(names)), 4))
        self.assertLessEqual(max(map(len, groups)) - min(map(len, groups)), 1)
        self.assertEqual(runner.partition([], 4), [[]])
        with self.assertRaisesRegex(ValueError, "duplicate"):
            runner.partition(["TestOne", "TestOne"], 4)

    def test_inventory_includes_examples_and_fuzz_seeds_but_not_benchmarks(self):
        self.assertEqual(runner.inventory(b"TestOne\nExampleOne\nFuzzOne\nBenchmarkOne\n"),
                         ["TestOne", "ExampleOne", "FuzzOne"])
        with self.assertRaisesRegex(ValueError, "unexpected"):
            runner.inventory(b"unrecognized output\n")

    def test_partitions_own_default_state_and_reuse_go_caches(self):
        with tempfile.TemporaryDirectory(prefix="native-env-") as directory:
            root = Path(directory)
            original = {"HOME": "/outside", "MESH_CONFIG_DIR": "/outside/config", "GOCACHE": "/cache"}
            first = runner.isolated_environment(original, root / "one")
            second = runner.isolated_environment(original, root / "two")
        self.assertNotEqual(first["MESH_STATE_DIR"], second["MESH_STATE_DIR"])
        self.assertNotEqual(first["MESH_CONFIG_DIR"], original["MESH_CONFIG_DIR"])
        self.assertEqual(first["GOCACHE"], original["GOCACHE"])
        self.assertEqual(original["HOME"], "/outside")

    def test_coverage_rejects_missing_duplicate_unselected_and_failed_cases(self):
        events = [{"Test": "TestOne", "Action": "run"}, {"Test": "TestOne", "Action": "pass"}]
        runner.check_coverage(["TestOne"], events)
        runner.check_coverage(["TestOne"], [events[0], {"Test": "TestOne", "Action": "skip"}])
        with self.assertRaisesRegex(ValueError, "required native tests did not pass"):
            runner.check_coverage(["TestOne"], [events[0], {"Test": "TestOne", "Action": "skip"}], ["TestOne"])
        bad = (events[:1], events + events, events + [{"Test": "TestOther", "Action": "run"}],
               [events[0], {"Test": "TestOne", "Action": "fail"}])
        for entries in bad:
            with self.subTest(entries=entries), self.assertRaises(ValueError):
                runner.check_coverage(["TestOne"], entries)

    def test_workflow_keeps_native_matrix_bounds_artifacts_and_blocking_runner(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        job = workflow.split("  native:\n", 1)[1].split("\n  quality:", 1)[0]
        for contract in ("&& 85 || (needs.changes.outputs.installed == 'true' && 80 || 40) }}",
                         "runner: ubuntu-24.04", "runner: macos-15",
                         'python3 scripts/native_socket_runner.py --output "$RUNNER_TEMP/native-socket-results.jsonl"',
                         "native-socket-results.schedule.json"):
            self.assertIn(contract, job)
        self.assertNotIn("continue-on-error", job)
        self.assertEqual(runner.ALARM, "350s")
        self.assertTrue(set(runner.ENROLLMENT) <= set(runner.LINUX_TESTS["cli"]))
        self.assertEqual(runner.PACKAGES, ("daemon", "cli", "worker", "paths", "testenv", "machinename", "sockdiag"))


    def test_linux_socket_selection_requires_the_actual_runtime_cases(self):
        available = ["TestSocketFixturesBindUnderLongScratchRoot", "TestServeRejectsLongSocketPathPromptly", "TestOther"]
        self.assertEqual(set(runner.selected_tests("daemon", available, runner.LINUX_TESTS)), set(available[:2]))
        with self.assertRaisesRegex(ValueError, "missing native socket tests"):
            runner.selected_tests("daemon", available[1:], runner.LINUX_TESTS)


class ProcessTest(unittest.IsolatedAsyncioTestCase):
    async def test_term_denial_accepts_only_a_disappeared_group(self):
        process = AsyncMock(pid=12345)
        denied = PermissionError(1, "Operation not permitted")
        with patch.object(runner.os, "killpg", side_effect=[denied, ProcessLookupError()]) as killpg, \
                patch.object(runner.asyncio, "sleep", AsyncMock()) as sleep:
            await runner.stop_group(process)
        self.assertEqual(killpg.call_args_list, [call(process.pid, signal.SIGTERM), call(process.pid, 0)])
        sleep.assert_awaited_once_with(0.1)
        process.wait.assert_awaited_once()

    async def test_term_denial_keeps_existing_and_inaccessible_groups_blocking(self):
        for probe in (None, PermissionError(1, "Group remains inaccessible")):
            await self.check_term_denial(probe)

    async def check_term_denial(self, probe):
        process = AsyncMock(pid=12345)
        denied = PermissionError(1, "Operation not permitted")
        with patch.object(runner.os, "killpg", side_effect=[denied, probe]) as killpg, \
                patch.object(runner.asyncio, "sleep", AsyncMock()) as sleep, \
                self.assertRaises(PermissionError):
            await runner.stop_group(process)
        self.assertEqual(killpg.call_args_list, [call(process.pid, signal.SIGTERM), call(process.pid, 0)])
        sleep.assert_awaited_once_with(0.1)
        process.wait.assert_not_awaited()

    async def test_protocol_failure_propagates_after_denied_group_disappears(self):
        with patch.object(runner.os, "killpg", side_effect=[PermissionError(), ProcessLookupError()]), \
                self.assertRaises(json.JSONDecodeError):
            await runner.command((sys.executable, "-c", "print('bad JSON')"), Path.cwd(), os.environ,
                                 json.loads)

    async def test_kill_denial_remains_blocking(self):
        process = AsyncMock(pid=12345)
        denied = PermissionError(1, "Operation not permitted")
        with patch.object(runner.os, "killpg", side_effect=[None, denied]), \
                patch.object(runner.asyncio, "sleep", AsyncMock()), self.assertRaises(PermissionError) as caught:
            await runner.stop_group(process)
        self.assertIs(caught.exception, denied)
        process.wait.assert_not_awaited()

    async def test_setup_and_shard_failures_remove_scratch(self):
        with tempfile.TemporaryDirectory(prefix="native-cleanup-") as directory:
            root = Path(directory)
            await self.check_failure_cleanup(root, RuntimeError("compile failed"), None)
            await self.check_failure_cleanup(root, None, RuntimeError("shard failed"))

    async def check_failure_cleanup(self, root, setup_error, shard_error):
        output = root / "results.jsonl"
        with patch.object(runner, "prepare", AsyncMock(return_value=[], side_effect=setup_error)), \
                patch.object(runner, "run_shards", AsyncMock(side_effect=shard_error)), \
                self.assertRaisesRegex(RuntimeError, str(setup_error or shard_error)):
            await runner.run(root, output, root, root)
        schedule = json.loads(output.with_suffix(".schedule.json").read_text())
        self.assertEqual(schedule["status"], "fail")
        self.assertTrue(schedule["scratch"]["removed"])
        self.assertFalse(Path(schedule["scratch"]["short"]).exists())
        self.assertFalse(Path(schedule["scratch"]["long"]).exists())

    async def test_nonzero_command_and_invalid_protocol_propagate(self):
        with self.assertRaises(FileNotFoundError):
            await runner.command(("/nonexistent/native-runner-command",), Path.cwd(), os.environ)
        with self.assertRaisesRegex(RuntimeError, "exited 7"):
            await runner.command((sys.executable, "-c", "raise SystemExit(7)"), Path.cwd(), os.environ)
        with self.assertRaises(json.JSONDecodeError):
            await runner.command((sys.executable, "-c", "print('bad JSON')"), Path.cwd(), os.environ,
                                 json.loads)

    async def test_metadata_command_failure_preserves_stderr_and_exit_status(self):
        source = "import sys; print('partial metadata'); print('metadata failed',file=sys.stderr); sys.exit(7)"
        with self.assertRaisesRegex(RuntimeError, "exited 7: partial metadata\\nmetadata failed"):
            await runner.command((sys.executable, "-c", source), Path.cwd(), os.environ, separate_stderr=True)

    async def test_command_and_protocol_failure_stop_surviving_child(self):
        with tempfile.TemporaryDirectory(prefix="native-failure-") as directory:
            await self.check_child_failure(Path(directory), "raise SystemExit(7)", None, RuntimeError)
            await self.check_child_failure(Path(directory), "print('bad JSON',flush=True); time.sleep(60)",
                                           json.loads, json.JSONDecodeError)

    async def check_child_failure(self, root, ending, consume, error):
        pidfile = root / "pids"
        source = self.fixture_source(pidfile, ending)
        task = asyncio.create_task(runner.command((sys.executable, "-c", source), root, os.environ, consume))
        try:
            with self.assertRaises(error):
                await task
            self.assert_fixture_stopped(pidfile)
        finally:
            await self.cleanup_fixture(task, pidfile)
            pidfile.unlink(missing_ok=True)

    async def test_cancellation_stops_process_group_before_returning(self):
        with tempfile.TemporaryDirectory(prefix="native-cancel-") as directory:
            await self.check_cancel(Path(directory))

    async def test_cancellation_during_creation_handoff_stops_process_group(self):
        with tempfile.TemporaryDirectory(prefix="native-handoff-") as directory:
            await self.check_handoff(Path(directory))

    async def test_repeated_cancellation_during_creation_handoff(self):
        with tempfile.TemporaryDirectory(prefix="native-repeat-") as directory:
            await self.check_handoff(Path(directory), repeat=True)

    async def test_repeated_cancellation_during_group_cleanup(self):
        stopping = asyncio.Event()
        killpg = os.killpg

        def signal_group(pid, signum):
            killpg(pid, signum)
            if signum == signal.SIGTERM:
                stopping.set()

        with tempfile.TemporaryDirectory(prefix="native-stopping-") as directory:
            with patch.object(runner.os, "killpg", signal_group):
                await self.check_cancel(Path(directory), stopping=stopping)

    async def check_handoff(self, root, repeat=False):
        release = asyncio.Event()
        cleaning = asyncio.Event()
        create = asyncio.create_subprocess_exec
        stop_created_group = runner.stop_created_group
        processes = []

        async def delayed_create(*args, **kwargs):
            process = await create(*args, **kwargs)
            processes.append(process)
            await release.wait()
            return process

        async def stop_creation(creation):
            cleaning.set()
            await stop_created_group(creation)

        try:
            with patch.object(runner.asyncio, "create_subprocess_exec", delayed_create), \
                    patch.object(runner, "stop_created_group", stop_creation):
                await self.check_cancel(root, release, cleaning if repeat else None)
        finally:
            for process in processes:
                await runner.stop_group(process)

    def fixture_source(self, pidfile, ending):
        pending = str(pidfile) + ".pending"
        return ("import os,signal,subprocess,sys,time; "
                "signal.signal(signal.SIGTERM, signal.SIG_IGN); "
                "child=subprocess.Popen([sys.executable,'-c','import time; time.sleep(60)'],"
                "stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL); "
                f"open({pending!r},'w').write(f'{{os.getpid()}} {{child.pid}}'); "
                f"os.rename({pending!r},{str(pidfile)!r}); " + ending)

    async def check_cancel(self, root, release=None, cleaning=None, stopping=None):
        pidfile = root / "pids"
        source = self.fixture_source(pidfile, "time.sleep(60)")
        task = asyncio.create_task(runner.command((sys.executable, "-c", source), root, os.environ))
        try:
            await self.await_file(pidfile)
            parent, child = map(int, pidfile.read_text().split())
            self.assertEqual(os.getpgid(parent), parent)
            self.assertEqual(os.getpgid(child), parent)
            task.cancel()
            await self.cancel_again(task, cleaning or stopping)
            if release is not None:
                release.set()
            await self.check_cancelled(task, pidfile)
        finally:
            if release is not None:
                release.set()
            await self.cleanup_fixture(task, pidfile)

    async def cancel_again(self, task, event):
        if event is None:
            return
        await asyncio.wait_for(event.wait(), timeout=5)
        self.assertFalse(task.done())
        task.cancel()

    async def check_cancelled(self, task, pidfile):
        with self.assertRaises(asyncio.CancelledError):
            await task
        self.assert_fixture_stopped(pidfile)

    def assert_fixture_stopped(self, pidfile):
        parent, child = map(int, pidfile.read_text().split())
        self.assert_stopped(parent)
        self.assert_stopped(child)

    async def cleanup_fixture(self, task, pidfile):
        if not task.done():
            task.cancel()
        await asyncio.gather(task, return_exceptions=True)
        if not pidfile.exists():
            return
        parent, child = map(int, pidfile.read_text().split())
        try:
            self.assertEqual(os.getpgid(parent), parent)
            os.killpg(parent, signal.SIGKILL)
        except ProcessLookupError:
            # A reaped leader can leave the fixture child in its original group.
            self.kill_fixture_child(parent, child)

    def kill_fixture_child(self, parent, child):
        try:
            self.assertEqual(os.getpgid(child), parent)
            os.killpg(parent, signal.SIGKILL)
        except ProcessLookupError:
            pass

    async def await_file(self, path):
        await asyncio.wait_for(self.poll_file(path), timeout=5)

    async def poll_file(self, path):
        while not path.exists():
            await asyncio.sleep(0.01)

    def assert_stopped(self, pid):
        # An orphan zombie may await the OS reaper, but cannot execute or retain open files.
        result = subprocess.run(("ps", "-o", "stat=", "-p", str(pid)), capture_output=True, text=True, check=False)
        self.assertTrue(not result.stdout.strip() or result.stdout.strip().startswith("Z"), result.stdout)

    async def test_execution_is_bounded_and_keeps_other_failures_blocking(self):
        active = 0
        peak = 0

        async def fake_execute(shard, semaphore, env, output):
            nonlocal active, peak
            async with semaphore:
                active += 1
                peak = max(active, peak)
                await asyncio.sleep(0.001)
                active -= 1
                shard["status"] = "fail" if shard["id"] == "3" else "pass"

        shards = [{"id": str(index)} for index in range(12)]
        with patch.object(runner, "execute", fake_execute), self.assertRaisesRegex(RuntimeError, "3"):
            await runner.run_shards(shards, {}, io.StringIO())
        self.assertEqual(peak, runner.CONCURRENCY)
        self.assertEqual(sum(shard["status"] == "pass" for shard in shards), 11)


GO_FIXTURE = '''package cli
import (
    "fmt"
    "os"
    "testing"
    "time"
)
type Socket struct{}
func TestMain(m *testing.M) {
    if os.Getenv("NATIVE_FIXTURE_EXIT") != "" { os.Exit(9) }
    if os.Getenv("NATIVE_FIXTURE_OMIT") != "" { os.Exit(0) }
    code := m.Run()
    if os.Getenv("NATIVE_FIXTURE_HIDE_FAILURE") != "" { os.Exit(0) }
    os.Exit(code)
}
func TestOne(t *testing.T) {
    cwd, _ := os.Getwd()
    if cwd != os.Getenv("NATIVE_FIXTURE_CWD") { t.Fatal("wrong cwd", cwd) }
    if os.Getenv("NATIVE_FIXTURE_FAIL") != "" { t.Fatal("controlled failure") }
    if os.Getenv("NATIVE_FIXTURE_HANG") != "" { time.Sleep(time.Second) }
    t.Run("subcase", func(t *testing.T) { t.Log("subcase ran") })
}
func TestTwo(t *testing.T) { t.Log("two ran") }
func TestSkip(t *testing.T) { t.Skip("intentional fixture skip") }
func ExampleSocket() { fmt.Println("example ran")
    // Output: example ran
}
func FuzzSocket(f *testing.F) { f.Add("seed"); f.Fuzz(func(t *testing.T, s string) {}) }
func BenchmarkSocket(b *testing.B) { panic("benchmarks must not run") }
'''


class SelectionTest(unittest.IsolatedAsyncioTestCase):
    async def test_full_daemon_inventory_shares_one_binary_across_isolated_shards(self):
        names = [f"TestDaemon{index}" for index in range(17)]
        inventory = b"fixture/daemon\t/daemon\tdaemon\n"
        responses = [inventory, b"", b"/go/test2json", "\n".join(names).encode()]
        with tempfile.TemporaryDirectory(prefix="native-daemon-") as directory:
            root = Path(directory)
            with patch.object(runner, "command", AsyncMock(side_effect=responses)) as commands:
                shards = await runner.prepare(root, root / "bin", {}, ("daemon",), must_pass=names[:2])
        self.assertEqual(len(shards), 4)
        self.assertEqual(len({shard["environmentRoot"] for shard in shards}), len(shards))
        self.assertEqual(len({shard["binary"] for shard in shards}), 1)
        self.assertEqual(sum(call.args[0][:2] == ("go", "test") for call in commands.call_args_list), 1)
        self.assertCountEqual([name for shard in shards for name in shard["tests"]], names)
        self.assertCountEqual([name for shard in shards for name in shard["mustPass"]], names[:2])

    async def test_focused_selection_reaches_each_package(self):
        with tempfile.TemporaryDirectory(prefix="native-selection-") as directory:
            root = Path(directory)
            inventory = b"fixture/daemon\t/daemon\tdaemon\nfixture/worker\t/worker\tworker\n"
            responses = [inventory, b"", b"/go/test2json", b"TestDaemon\nTestOther\nTestMore\n", b"TestWorker\n"]
            tests = {"daemon": ("TestDaemon", "TestMore"), "worker": ("TestWorker",)}
            with patch.object(runner, "command", AsyncMock(side_effect=responses)):
                result = await runner.prepare(root, root / "binaries", {}, tuple(tests), tests=tests, must_pass=("TestWorker",))
        self.assertEqual([shard["tests"] for shard in result], [["TestDaemon", "TestMore"], ["TestWorker"]])
        self.assertEqual([shard["mustPass"] for shard in result], [[], ["TestWorker"]])


class BinaryTest(unittest.TestCase):
    def test_actual_race_binary_discovery_execution_and_testmain_errors(self):
        with tempfile.TemporaryDirectory(prefix="native-binary-") as directory:
            physical = Path(directory) / "physical"
            physical.mkdir()
            alias = Path(directory) / "alias"
            alias.symlink_to(physical, target_is_directory=True)
            self.check_binary(alias)

    def check_binary(self, root):
        root = root.resolve()
        package = root / "internal/cli"
        package.mkdir(parents=True)
        (root / "go.mod").write_text("module fixture\n\ngo 1.27.4\n")
        (package / "fixture_test.go").write_text(GO_FIXTURE)
        binaries = root / "binaries"
        binaries.mkdir()
        tools = root / "tools"
        tools.mkdir()
        real_go = shutil.which("go")
        wrapper = tools / "go"
        wrapper.write_text(f"#!{sys.executable}\nimport os,sys\n"
                           "if sys.argv[1] == 'list': print('go: downloading fixture metadata', file=sys.stderr)\n"
                           f"os.execv({real_go!r}, [{real_go!r}] + sys.argv[1:])\n")
        wrapper.chmod(0o755)
        env = os.environ | {"NATIVE_FIXTURE_CWD": str(package), "PATH": str(tools) + os.pathsep + os.environ["PATH"]}
        diagnostics = io.StringIO()
        with patch.object(runner, "command", wraps=runner.command) as commands, contextlib.redirect_stderr(diagnostics):
            shards = asyncio.run(runner.prepare(root, binaries, env, ("cli",)))
        self.assertIn("go: downloading fixture metadata", diagnostics.getvalue())
        builds = [call.args[0] for call in commands.call_args_list if call.args[0][:2] == ("go", "test")]
        self.assertEqual(len(builds), 1)
        self.assertIn("-race", builds[0])
        self.assertIn("-c", builds[0])
        self.assertEqual(len(shards), 4)
        self.assertEqual(sum(len(shard["tests"]) for shard in shards), 5)
        output = io.StringIO()
        with contextlib.redirect_stdout(io.StringIO()):
            asyncio.run(runner.run_shards(shards, env, output))
        events = [json.loads(line) for line in output.getvalue().splitlines()]
        self.assertTrue(any(event.get("Test") == "FuzzSocket/seed#0" for event in events))
        self.assertTrue(any(event.get("Test") == "TestOne/subcase" for event in events))
        for mode in ("FAIL", "EXIT", "OMIT", "HIDE_FAILURE", "HANG"):
            self.check_failure(shards, env, mode)

    def check_failure(self, shards, env, mode):
        environment = env | {f"NATIVE_FIXTURE_{mode}": "1"}
        if mode == "HIDE_FAILURE":
            environment["NATIVE_FIXTURE_FAIL"] = "1"
        alarm = "50ms" if mode == "HANG" else runner.ALARM
        with patch.object(runner, "ALARM", alarm), contextlib.redirect_stdout(io.StringIO()), self.assertRaisesRegex(RuntimeError, "failed"):
            asyncio.run(runner.run_shards(shards, environment, io.StringIO()))


class ScriptedControlServer:
    """Single-threaded framed Unix listener for deterministic peer and cap tests."""

    def __init__(self, path, steps):
        self.path = path
        self.steps = list(steps)
        self.accepted = 0
        self.requests = []
        self._stopped = threading.Event()
        self.listener = socket.socket(socket.AF_UNIX)
        self.listener.settimeout(0.05)
        self.listener.bind(str(path))
        self.listener.listen(8)
        self.thread = threading.Thread(target=self._serve, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_args):
        self._stopped.set()
        try:
            self.listener.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        self.listener.close()
        self.thread.join(timeout=2)

    def _serve(self):
        held = []
        try:
            for action, reply in self.steps:
                conn = self._accept()
                if conn is None:
                    return
                self.accepted += 1
                self._run_step(conn, action, reply, held)
        except OSError:
            return
        finally:
            for conn in held:
                conn.close()

    def _accept(self):
        while not self._stopped.is_set():
            try:
                conn, _ = self.listener.accept()
                return conn
            except TimeoutError:
                continue
        return None

    def _run_step(self, conn, action, reply, held):
        conn.settimeout(5)
        frame = _read_frame(conn)
        if frame is not None:
            self.requests.append(frame)
            _write_frame(conn, reply)
        if action == "hold":
            held.append(conn)
            return
        conn.close()
        if action == "release-held":
            while held:
                held.pop().close()


def _read_frame(conn):
    header = _recv_exact(conn, 5)
    if not header:
        return None
    length = struct.unpack(">I", header[1:])[0]
    payload = _recv_exact(conn, length)
    return json.loads(payload) if payload else None


def _write_frame(conn, value):
    reply = json.dumps(value).encode()
    conn.sendall(b"\x01" + struct.pack(">I", len(reply)) + reply)


def _recv_exact(conn, length):
    buf = b""
    while len(buf) < length:
        chunk = conn.recv(length - len(buf))
        if not chunk:
            return b""
        buf += chunk
    return buf


class UnixSlotContentionTest(unittest.TestCase):
    def test_control_for_peer_uses_one_connection_and_rejects_mismatched_pid(self):
        with tempfile.TemporaryDirectory(prefix="mesh-peer-", dir="/tmp") as directory:
            state = Path(directory)
            fake = SimpleNamespace(state=state)
            steps = [
                ("close", None),
                ("close", {"type": "host.info.result", "host": {"id": "host-1"}}),
            ]
            with ScriptedControlServer(state / "daemon.sock", steps) as server, installed_clock.Clock(10).activate():
                self.assertIsNone(installed_native.control_for_peer(fake, os.getpid() + 1, "host.info"))
                reply = installed_native.control_for_peer(fake, os.getpid(), "host.info")
        self.assertEqual(reply, {"type": "host.info.result", "host": {"id": "host-1"}})
        self.assertEqual(server.accepted, 2)
        self.assertEqual(len(server.requests), 1)

    def test_control_when_slot_free_retries_cap_refusal_and_propagates_other_errors(self):
        unrelated = "open /tmp/daemon: Unix control connection cap (1) reached: permission denied"
        with tempfile.TemporaryDirectory(prefix="mesh-cap-", dir="/tmp") as directory:
            state = Path(directory)
            fake = SimpleNamespace(state=state)
            steps = [
                ("hold", {"type": "host.info.result", "host": {"id": "host-1"}}),
                ("release-held", {"type": "error", "message": "daemon: Unix control connection cap (1) reached"}),
                ("close", {"type": "session.list.result", "sessions": [{"id": "ABCD"}]}),
                ("close", {"type": "error", "message": unrelated}),
            ]
            with ScriptedControlServer(state / "daemon.sock", steps) as server, \
                    installed_clock.Clock(10).activate(), socket.socket(socket.AF_UNIX) as holder:
                holder.settimeout(2)
                holder.connect(str(state / "daemon.sock"))
                deadline_ns = installed_clock.parent_deadline(2)
                held = installed_native.controls.round_trip_connection(
                    holder, {"type": "host.info", "requestId": "hold"}, deadline_ns=deadline_ns
                )
                self.assertEqual(held["type"], "host.info.result")
                ok = installed_native.control_when_slot_free(fake, "session.list")
                other = installed_native.control_when_slot_free(fake, "host.info")
        self.assertEqual(server.accepted, 4)
        self.assertEqual(ok["sessions"], [{"id": "ABCD"}])
        self.assertEqual(other, {"type": "error", "message": unrelated})

    def test_run_update_when_slot_free_retries_only_explicit_cap_refusal(self):
        cap_msg = "cli: daemon rejected update: daemon: Unix control connection cap (1) reached\n"
        unrelated = "open /tmp/daemon: Unix control connection cap (1) reached: permission denied\n"
        cap = subprocess.CompletedProcess(["mesh", "update"], 1, "", cap_msg)
        ok = subprocess.CompletedProcess(["mesh", "update"], 0, "Mesh will check for an update.\n", "")
        other = subprocess.CompletedProcess(["mesh", "update"], 1, "", unrelated)
        with installed_clock.Clock(10).activate(), patch.object(native_services, "command", side_effect=[cap, ok]) as mocked:
            output = installed_native.run_update_when_slot_free("mesh", {})
        self.assertEqual(output, "Mesh will check for an update.")
        self.assertEqual(mocked.call_count, 2)
        with installed_clock.Clock(10).activate(), patch.object(native_services, "command", side_effect=[other]) as mocked:
            with self.assertRaisesRegex(RuntimeError, "permission denied"):
                installed_native.run_update_when_slot_free("mesh", {})
        self.assertEqual(mocked.call_count, 1)

    def test_scripted_server_teardown_joins_worker_and_closes_held_socket_on_early_exit(self):
        steps = [
            ("hold", {"type": "host.info.result", "host": {"id": "host-1"}}),
            ("release-held", {"type": "error", "message": "daemon: Unix control connection cap (1) reached"}),
        ]
        with tempfile.TemporaryDirectory(prefix="mesh-early-", dir="/tmp") as directory, \
                socket.socket(socket.AF_UNIX) as holder:
            path = Path(directory) / "daemon.sock"
            with ScriptedControlServer(path, steps) as server, installed_clock.Clock(10).activate():
                holder.settimeout(2)
                holder.connect(str(path))
                held = installed_native.controls.round_trip_connection(
                    holder, {"type": "host.info", "requestId": "hold"}, deadline_ns=installed_clock.parent_deadline(2)
                )
                self.assertEqual(held["type"], "host.info.result")
            self.assertFalse(server.thread.is_alive())
            self.assertEqual(holder.recv(1), b"")


if __name__ == "__main__":
    unittest.main()
