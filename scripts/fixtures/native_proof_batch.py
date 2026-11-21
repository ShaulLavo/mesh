"""Run independent native source cases with private state and proof output."""
from concurrent.futures import FIRST_COMPLETED, CancelledError, ThreadPoolExecutor, wait
from contextlib import contextmanager
from pathlib import Path
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time

from fixtures import installed_clock

CASE_LIMIT = 2


class Batch:
    signal_number = 0
    stopping = False

    def interrupted(self, number, _frame):
        self.signal_number = number

    def check(self):
        if self.signal_number:
            raise SystemExit(128 + self.signal_number)
        if self.stopping:
            raise CancelledError("another native source failed")


@contextmanager
def cancel_on_signal():
    batch = Batch()
    previous = {number: signal.signal(number, batch.interrupted) for number in (signal.SIGINT, signal.SIGTERM)}
    try:
        yield batch
    finally:
        for number, handler in previous.items():
            signal.signal(number, handler)


class CleanupError(RuntimeError):
    pass


def scoped_processes(group, scratch, known, deadline):
    census = subprocess.run(["ps", "-axww", "-o", "pid=,ppid=,pgid=,uid=,lstart=,stat=,command="],
                            capture_output=True, text=True, check=True,
                            timeout=installed_clock.remaining_until(deadline, 2))
    rows = {}
    owned = {}
    for line in census.stdout.splitlines():
        fields = line.split(maxsplit=10)
        if len(fields) != 11 or fields[3] != str(os.getuid()) or fields[9].startswith("Z"):
            continue
        pid, parent, pgid = map(int, fields[:3])
        birth, command = " ".join(fields[3:9]), fields[10]
        rows[pid] = (parent, birth)
        if pgid == group or known.get(pid) == birth or worker_in_scratch(command, scratch):
            owned[pid] = birth
    while True:
        children = {pid: birth for pid, (parent, birth) in rows.items() if parent in owned}
        if children.keys() <= owned.keys():
            return owned
        owned.update(children)


def worker_in_scratch(command, scratch):
    # Daemons start session workers in new groups, and their shells have their own PTYs.
    return " session-worker " in command and f" --dir {scratch}/" in command


def wait_for_cleanup(process, scratch, owned, until, deadline):
    while owned and time.monotonic_ns() < until:
        process.poll()
        owned = scoped_processes(process.pid, scratch, owned, deadline)
        if owned:
            time.sleep(0.025)
    return owned


def clean_command(process, scratch):
    deadline = installed_clock.parent_deadline(7)
    owned = scoped_processes(process.pid, scratch, {}, deadline)
    if not owned:
        process.wait(timeout=installed_clock.remaining_until(deadline, 7))
        return False
    # Let the transition shell run its EXIT trap before forcing down its detached workers.
    installed_clock.send_group(process.pid, signal.SIGTERM)
    grace = installed_clock.parent_deadline(2)
    owned = wait_for_cleanup(process, scratch, owned, grace, deadline)
    if owned:
        installed_clock.send_group(process.pid, signal.SIGKILL)
        installed_clock.signal_descendants(owned, signal.SIGKILL, deadline)
        if wait_for_cleanup(process, scratch, owned, deadline, deadline):
            raise RuntimeError("owned native processes still running")
    process.wait(timeout=installed_clock.remaining_until(deadline, 7))
    return True


def wait_for_result(process, batch, command):
    deadline = installed_clock.parent_deadline(600)
    while True:
        batch.check()
        try:
            return process.wait(timeout=installed_clock.remaining_until(deadline, 0.1))
        except installed_clock.ClockExpired:
            raise subprocess.TimeoutExpired(command, 600) from None
        except subprocess.TimeoutExpired:
            continue


def execute(batch, scratch, command, environment, log):
    batch.check()
    with log.open("wb") as stream:
        process = subprocess.Popen(command, env=environment, stdout=stream, stderr=subprocess.STDOUT, start_new_session=True)
    try:
        status = wait_for_result(process, batch, command)
    finally:
        try:
            leaked = clean_command(process, scratch)
        except Exception as error:
            raise CleanupError(f"native cleanup unconfirmed; retained {scratch}, see {log}") from error
    if status or leaked:
        raise RuntimeError(f"native proof failed (exit {status}, leaked processes {leaked}), see {log}")


def prove_case(batch, prove_source, args, environment, source, output):
    batch.check()
    scratch = Path(tempfile.mkdtemp(prefix="mp-", suffix=".noindex", dir="/tmp")).resolve()
    cleaned = True
    try:
        case_env = environment | dict.fromkeys(("TMPDIR", "TMP", "TEMP", "MESH_SHORT_TMP"), str(scratch))
        output.mkdir()
        return prove_source(args, case_env, *source, output, lambda *command: execute(batch, scratch, *command))
    except CleanupError as error:
        cleaned = False
        print(error, file=sys.stderr, flush=True)
        raise
    finally:
        if cleaned:
            shutil.rmtree(scratch)


def run_cases(batch, cases, run_case):
    queued = iter(enumerate(cases))
    pending, results = {}, [None] * len(cases)
    pool = ThreadPoolExecutor(max_workers=CASE_LIMIT)
    try:
        refill(pool, batch, pending, queued, run_case)
        while pending:
            collect_completed(pending, results)
            refill(pool, batch, pending, queued, run_case)
    finally:
        batch.stopping = bool(pending)
        pool.shutdown(wait=True, cancel_futures=True)
    return results


def collect_completed(pending, results):
    for future in wait(pending, return_when=FIRST_COMPLETED).done:
        results[pending.pop(future)] = future.result()


def refill(pool, batch, pending, queued, run_case):
    while len(pending) < CASE_LIMIT:
        batch.check()
        item = next(queued, None)
        if item is None:
            return
        index, case = item
        pending[pool.submit(run_case, case)] = index


def merge_case(source, target):
    for directory, _, files in os.walk(source):
        parent = target / Path(directory).relative_to(source)
        parent.mkdir(parents=True, exist_ok=True)
        for name in files:
            merge_file(Path(directory) / name, parent / name)


def merge_file(original, final):
    if not final.exists():
        original.rename(final)
        return
    if final.read_bytes() != original.read_bytes():
        raise ValueError(f"native source produced conflicting evidence: {final}")


def prove(batch, args, environment, sources, prove_source):
    names = [evidence["version"] for _, evidence in sources]
    if len(set(names)) != len(names) or any(not re.fullmatch(r"[a-zA-Z0-9_-][a-zA-Z0-9_.-]*", name) for name in names):
        raise ValueError("parallel native batch requires unique source case names")
    if (args.output / "proofs").exists():
        raise ValueError("parallel native batch requires a fresh proof output")
    staging = args.output / "cases"
    staging.mkdir()

    def run_case(source):
        return prove_case(batch, prove_source, args, environment, source, staging / source[1]["version"])

    results = run_cases(batch, sources, run_case)
    for name in names:
        batch.check()
        merge_case(staging / name, args.output)
    shutil.rmtree(staging)
    return results
