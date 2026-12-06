"""Shared native process and terminal helpers for the signed successor fixture."""
import importlib
import json
import os
from pathlib import Path
import re
import socket
import struct
import subprocess
import sys

from fixtures import installed_clock, native_services

REPO = Path(__file__).resolve().parents[2]
HELPERS = REPO / "integration" / "helpers"
sys.path.insert(0, str(HELPERS))
terminal_module = importlib.import_module("terminal_window")
controls = importlib.import_module("mesh_control")


def cleanup_all(actions):
    failures = []
    for action in actions:
        try:
            installed_clock.timeout()
        except installed_clock.ClockExpired as error:
            installed_clock.failure()
            failures.append(str(error))
            break
        try:
            action()
        except BaseException as error:
            installed_clock.failure()
            failures.append(str(error))
    if failures:
        raise RuntimeError("; ".join(failures))


def socket_peer_pid(connection):
    if sys.platform == "darwin":
        return connection.getsockopt(0, 2)
    return struct.unpack("3i", connection.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))[0]


def peer_pid(path):
    with socket.socket(socket.AF_UNIX) as connection:
        connection.settimeout(installed_clock.timeout())
        connection.connect(str(path))
        return socket_peer_pid(connection)


def process_stamp(pid):
    result = subprocess.run(["ps", "-p", str(pid), "-o", "uid=", "-o", "lstart="], capture_output=True, text=True, timeout=installed_clock.timeout(), check=False)
    if result.returncode == 1 and not native_services.alive(pid):
        return None
    if result.returncode or not result.stdout.strip().startswith(str(os.getuid()) + " "):
        raise RuntimeError("session process UID or birth identity could not be verified")
    return result.stdout.strip()


def control(self, operation, **fields):
    deadline_ns = installed_clock.parent_deadline()
    return controls.round_trip(str(self.state / "daemon.sock"), {"type": operation, "requestId": "installed-native", **fields}, timeout=installed_clock.timeout(), deadline_ns=deadline_ns)


UNIX_CAP_MESSAGE = re.compile(r"^daemon: Unix control connection cap \([1-9][0-9]*\) reached$")
UNIX_CAP_UPDATE_STDERR = re.compile(
    r"^cli: daemon rejected update: daemon: Unix control connection cap \([1-9][0-9]*\) reached$"
)


def is_unix_cap_reply(reply):
    return reply.get("type") == "error" and bool(UNIX_CAP_MESSAGE.fullmatch(reply.get("message", "")))


def is_unix_cap_update_failure(result):
    return result.returncode != 0 and bool(UNIX_CAP_UPDATE_STDERR.fullmatch(result.stderr.strip()))


def control_when_slot_free(self, operation, **fields):
    def attempt():
        reply = control(self, operation, **fields)
        return None if is_unix_cap_reply(reply) else (reply,)

    return native_services.wait_for(attempt, f"Unix control slot stayed occupied during {operation}")[0]


def run_update_when_slot_free(binary, environment):
    def attempt():
        result = native_services.command([str(binary), "update"], environment, check=False)
        if result.returncode == 0:
            return (result.stdout.strip(),)
        if is_unix_cap_update_failure(result):
            return None
        detail = result.stderr.strip() or result.stdout.strip()
        raise RuntimeError(f"mesh update failed ({result.returncode}): {detail}")

    return native_services.wait_for(attempt, "Unix control slot stayed occupied during mesh update")[0]


def control_for_peer(self, expected_pid, operation, **fields):
    deadline_ns = installed_clock.parent_deadline()
    with socket.socket(socket.AF_UNIX) as connection:
        connection.settimeout(controls.remaining_socket_time(deadline_ns))
        connection.connect(str(self.state / "daemon.sock"))
        if socket_peer_pid(connection) != expected_pid:
            return None
        return controls.round_trip_connection(
            connection, {"type": operation, "requestId": "installed-native", **fields}, deadline_ns=deadline_ns
        )


def prepare_client(self):
    config = self.root / "cc"
    config.mkdir()
    environment = self.environment | {"MESH_STATE_DIR": str(self.root / "c"), "MESH_CONFIG_DIR": str(config)}
    result = subprocess.run([str(self.binary), "device", "identity", "--json"], env=environment,
        capture_output=True, text=True, check=True, timeout=installed_clock.timeout())
    client_id = json.loads(result.stdout)["id"]
    subprocess.run([str(self.binary), "device", "approve", "--allow-root", "--", client_id],
        env=self.environment, capture_output=True, text=True, check=True, timeout=installed_clock.timeout())
    reply = control_when_slot_free(self, "host.info")
    if "host" not in reply:
        raise RuntimeError(f"host.info failed during client setup: {reply}")
    host = reply["host"]
    self.remote_id = host["id"]
    path = config / "hosts.json"
    path.write_text(json.dumps({"version": 1, "hosts": [{"id": host["id"], "meshIdentity": host["meshIdentity"],
        "tailscaleName": "installed.fixture.test", "addresses": ["127.0.0.1"],
        "endpoint": f"ws://127.0.0.1:{self.port}/mesh"}]}))
    path.chmod(0o600)
    return environment
