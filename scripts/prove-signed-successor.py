#!/usr/bin/env python3
"""Prove that a signed successor restarts an installed daemon through its native manager."""
import argparse
import base64
import fcntl
import hashlib
import http.server
import json
import os
import plistlib
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from contextlib import contextmanager, nullcontext
from pathlib import Path
from xml.sax.saxutils import escape

# Keep imports of local fixture modules from leaving cache files in the checkout.
sys.dont_write_bytecode = True

from fixtures import installed_clock, installed_native, installed_paths, native_services, session_owner, shared_owner  # noqa: E402
from isolation import protected_cleanup, termination_cleanup  # noqa: E402

REPO = installed_native.REPO
HELPERS = installed_native.HELPERS
ASSETS = REPO / "scripts/install/assets"
CONTROL = installed_native.controls
TERM = installed_native.terminal_module
PLATFORMS = (("linux", "amd64"), ("linux", "arm64"), ("darwin", "arm64"))


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


SIGNER = REPO / "scripts/fixtures/signed-successor-signer"
BRIDGE_SHA = "461794ddfec91b7fd4da2c4145fad84d2cad4a9a"
BRIDGE_TAG, FROM_TAG, TO_TAG = "v0.1.360", "v0.1.361", "v0.1.362"


def fixture_key(directory):
    """Create a throwaway release key; fixture builds embed its public half."""
    key = directory / "signing.key"
    public = subprocess.run(["go", "run", str(SIGNER), "keygen", str(key)], capture_output=True, text=True,
                            check=True, timeout=installed_clock.timeout(), cwd=REPO).stdout.strip()
    return key, public


def build_fixture(directory, name, tag, public="", *, source=REPO, compatibility=""):
    output = directory / name
    flags = f"-X github.com/shaul/mesh/internal/release.Version={tag}"
    if public:
        flags += f" -X github.com/shaul/mesh/internal/release.UpdateKey={public}"
    if name != "from" and source == REPO:
        flags += " -X main.signedFixture=successor"
    if compatibility:
        flags += f" -X github.com/shaul/mesh/internal/release.updateFixtureCompatibility={compatibility}"
    subprocess.run(["go", "build", "-buildvcs=false", "-tags", "mesh_integration", "-ldflags", flags,
                    "-o", str(output), "./cmd/mesh"],
                   check=True, timeout=installed_clock.timeout(), cwd=source)
    return output


def bridge_source(directory):
    archive, source = directory / "bridge.tar", directory / "bridge-source"
    source.mkdir()
    with archive.open("wb") as out:
        subprocess.run(["git", "archive", BRIDGE_SHA], cwd=REPO, stdout=out,
                       check=True, timeout=installed_clock.timeout())
    native_services.command(["tar", "-xf", str(archive), "-C", str(source)])
    return source


def binary_build(path):
    build_info = native_services.command(["go", "version", "-m", str(path)]).stdout
    tags = re.search(r"^\s*build\s+-tags=(.*)$", build_info, re.MULTILINE)
    require(tags and "mesh_integration" in tags[1].strip('"').split(","),
            f"{path} must be built with -tags mesh_integration")
    build = json.loads(native_services.command([str(path), "version", "--json"]).stdout)
    require(re.fullmatch(r"v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)", build["version"]),
            f"{path} must report a stable fixture version")
    require(not build.get("modified") and build["digest"] == digest(path),
            f"{path} must report the digest of its unmodified build")
    return build


def version_order(build):
    return tuple(map(int, build["version"][1:].split(".")))


class Redirect(str):
    """An absolute address the release origin redirects to."""


class Origin(http.server.ThreadingHTTPServer):
    daemon_threads = False

    def __init__(self, baseline):
        self.tag = baseline
        self.assets = {}
        self.requests = []
        self.lock = threading.Lock()
        super().__init__(("127.0.0.1", 0), ReleaseRequest)

    @property
    def url(self):
        return f"http://127.0.0.1:{self.server_port}"

    def publish(self, tag, assets):
        with self.lock:
            self.tag = tag
            self.assets = {f"/download/{tag}/{name}": data for name, data in assets.items()}

    def response(self, path):
        with self.lock:
            self.requests.append(path)
            if path == "/latest":
                return Redirect(f"{self.url}/tag/{self.tag}")
            if path == f"/tag/{self.tag}":
                # The published bridge follows the redirect and decodes GitHub's API answer.
                return json.dumps({"tag_name": self.tag, "draft": False, "prerelease": False}).encode()
            return self.assets.get(path)

    def observed(self):
        with self.lock:
            return self.requests.copy()


class ReleaseRequest(http.server.BaseHTTPRequestHandler):
    timeout = 15

    def log_message(self, _format, *_args):
        pass

    def do_GET(self):
        value = self.server.response(self.path)
        if value is None:
            self.send_error(404)
            return
        if isinstance(value, Redirect):
            self.send_response(302)
            self.send_header("Location", value)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        if isinstance(value, Path):
            with value.open("rb") as stream:
                self.reply(os.fstat(stream.fileno()).st_size)
                shutil.copyfileobj(stream, self.wfile)
            return
        self.reply(len(value))
        self.wfile.write(value)

    def reply(self, size):
        self.send_response(200)
        self.send_header("Content-Length", str(size))
        self.end_headers()


@contextmanager
def release_origin(baseline):
    with Origin(baseline) as origin:
        thread = threading.Thread(target=origin.serve_forever)
        with protected_cleanup():
            thread.start()
        try:
            yield origin
        finally:
            stop_origin(origin, thread)


def stop_origin(origin, thread):
    with protected_cleanup():
        origin.shutdown()
        thread.join()


def signed_assets(path, build, key):
    platform = (build["platform"]["os"], build["platform"]["arch"])
    require(platform in PLATFORMS, f"unsupported native platform {platform}")
    entries = []
    for os_name, arch in PLATFORMS:
        name = f"mesh-{os_name}-{arch}"
        selected = (os_name, arch) == platform
        # The updater requires all platform entries. Only the native asset is served.
        size = path.stat().st_size if selected else len(name)
        sha = build["digest"] if selected else hashlib.sha256(name.encode()).hexdigest()
        entries.append({"platform": {"os": os_name, "arch": arch}, "filename": name,
                        "size": size, "sha256": sha})
    manifest = json.dumps({"project": "ShaulLavo/mesh", "tag": build["version"], "assets": entries}).encode()
    signature = subprocess.run(["go", "run", str(SIGNER), "sign", str(key)], input=manifest, capture_output=True,
                               check=True, timeout=installed_clock.timeout(), cwd=REPO).stdout.strip()
    asset = "mesh-" + "-".join(platform)
    return asset, {asset: path, "mesh-update-v2.json": manifest,
                   "mesh-update-v2.sig": base64.b64decode(signature, validate=True)}


class Unit:
    def __init__(self, root, binary, port, ssh_port, environment, assets, exhaust):
        self.manager = native_services.Manager(root)
        self.manager.label = "mesh-signed-proof-" + uuid.uuid4().hex
        environment["MESH_TEST_UPDATE_TRIAL"] = self.manager.label
        self.linux = self.manager.system == "Linux"
        if self.linux:
            self.manager.systemctl("show", "--property=Version")
            asset, extension = "mesh.service", ".service"
        else:
            self.manager.launchctl("print", self.manager.domain)
            asset, extension = "dev.shaulavo.mesh.plist", ".plist"
        self.name = self.manager.label + extension
        self.path = root / self.name
        self.link = None
        self.registered = False
        require(not self.manager.exists(), "fixture unit already exists")
        rendered = (assets / asset).read_text()
        if self.linux and exhaust:
            rendered = rendered.replace("[Unit]\n", "[Unit]\nStartLimitIntervalSec=60\nStartLimitBurst=3\n", 1)
        if self.linux and environment["MESH_TEST_SUCCESSOR_FAULT"] == "hard-hang":
            rendered = rendered.replace("[Service]\n", "[Service]\nTimeoutStopSec=35s\n", 1)
        replacements = {"BINARY": str(binary), "BINARY_DIR": str(binary.parent), "PORT": str(port),
                        "SSH_PORT": str(ssh_port), "WEBSOCKET_PATH": "/mesh", "STDOUT": str(root / "daemon.log"),
                        "STDERR": str(root / "daemon.err")}
        for key, value in replacements.items():
            rendered = rendered.replace(f"@MESH_{key}@", value if self.linux else escape(value))
        if environment["MESH_TEST_SUCCESSOR_FAULT"] == "good":
            rendered = rendered.replace("--websocket-path=/mesh", "--websocket-path=/mesh --unix-connection-limit=1")
        require("@MESH_" not in rendered, "production service asset contains an unresolved token")
        if self.linux:
            self.render_systemd(rendered, environment)
        else:
            self.render_launchd(rendered, environment, require_interactive=assets.resolve() == ASSETS.resolve())

    def render_systemd(self, rendered, environment):
        runtime = Path(self.manager.environment["XDG_RUNTIME_DIR"]) / "systemd/user"
        self.link = runtime / self.name
        lines = ["Environment=" + json.dumps(f"{key}={value}") for key, value in environment.items()]
        self.path.write_text(rendered + "\n[Service]\n" + "\n".join(lines) + "\n")

    def render_launchd(self, rendered, environment, *, require_interactive=True):
        plist = plistlib.loads(rendered.encode())
        plist["Label"] = self.manager.label
        plist["EnvironmentVariables"].update(environment)
        require(plist["KeepAlive"] is True and plist["AbandonProcessGroup"] is True,
                "launchd asset must restart the daemon and preserve detached workers")
        if require_interactive:
            require(plist.get("ProcessType") == "Interactive",
                    "launchd asset must set ProcessType to Interactive")
        self.path.write_bytes(plistlib.dumps(plist))

    def start(self):
        if self.linux:
            require(not os.path.lexists(self.link), "fixture unit path already exists")
        self.registered = True
        if self.linux:
            self.manager.systemctl("link", "--runtime", str(self.path))
            self.manager.systemctl("daemon-reload")
            self.manager.systemctl("start", self.name)
            return
        self.manager.launchctl("bootstrap", self.manager.domain, str(self.path))

    def properties(self):
        options = ["MainPID", "ExecMainPID", "ExecMainCode", "ExecMainStatus", "NRestarts", "Restart", "KillMode",
                   "ActiveState", "FragmentPath", "Result"]
        rows = self.manager.systemctl("show", self.name, "--property=" + ",".join(options)).stdout.splitlines()
        return dict(row.split("=", 1) for row in rows)

    def launch_description(self):
        return self.manager.launchctl("print", f"{self.manager.domain}/{self.manager.label}").stdout

    def exit_status(self, pid, observed):
        if not self.linux:
            status = re.search(r"^\s*last exit code = (\d+)\b", self.launch_description(), re.MULTILINE)
            return int(status[1]) if status else None
        if observed:
            return observed
        journal = native_services.command(["journalctl", "--user", "-u", self.name, "-o", "json", "--no-pager"],
                                          self.manager.environment)
        for line in journal.stdout.splitlines():
            row = json.loads(line)
            if row.get("EXIT_CODE") == "exited" and row.get("EXIT_STATUS") == "75":
                return 75
            if f"{self.name}: Main process exited, code=exited, status=75/" in row.get("MESSAGE", ""):
                return 75
        raise RuntimeError(f"systemd did not record exit status 75 for bridge PID {pid}")

    def stop(self):
        if not self.registered:
            return
        if self.linux:
            if self.manager.exists():
                self.manager.systemctl("stop", self.name)
            return
        self.manager.launchctl("bootout", f"{self.manager.domain}/{self.manager.label}", check=False)
        native_services.wait_for(lambda: not self.manager.exists(), "fixture launchd job did not stop")

    def unregister(self):
        if not self.registered:
            return
        if self.linux:
            installed_native.cleanup_all((self.unlink, self.reload_systemd))
        native_services.wait_for(lambda: not self.manager.exists(), "fixture unit still loaded after teardown")

    def unlink(self):
        if not os.path.lexists(self.link):
            return
        require(self.link.is_symlink() and self.link.resolve() == self.path,
                "fixture unit link no longer points to its owned file")
        self.link.unlink()

    def reload_systemd(self):
        self.manager.systemctl("daemon-reload")
        self.manager.systemctl("reset-failed", self.name, check=False)


class Proof:
    def __init__(self, root, source, origin, *, assets=ASSETS, fault="", exhaust=False, busy_port=0):
        self.root = root
        self.home, self.state = root / "home", root / "state"
        self.binary = self.home / ".local/bin/mesh"
        self.binary.parent.mkdir(parents=True)
        shutil.copy2(source, self.binary)
        self.state.mkdir(mode=0o700)
        tools, config = root / "tools", root / "config"
        tools.mkdir()
        config.mkdir()
        (tools / "tailscale").symlink_to(HELPERS / "fake_tailscale")
        status = root / "tailscale.json"
        tailnet = {"BackendState": "Running", "Self": {"DNSName": "installed.fixture.test.",
            "HostName": "installed", "TailscaleIPs": ["127.0.0.1"], "Online": True}, "Peer": {}}
        status.write_text(json.dumps(tailnet))
        tailnet["Self"]["TailscaleIPs"].append("::1")
        (self.state / "without-ssh.json").write_text(json.dumps(tailnet))
        self.environment = {"HOME": str(self.home), "PATH": str(tools) + ":/usr/local/bin:/usr/bin:/bin",
                            "MESH_STATE_DIR": str(self.state), "MESH_CONFIG_DIR": str(config),
                            "MESH_FAKE_TAILSCALE_STATUS": str(status), "TERM": "xterm-256color", "NO_COLOR": "1",
                            "SHELL": str(HELPERS / "window_shell.sh"), "NO_PROXY": "127.0.0.1",
                            "MESH_TEST_SIGNED_UPDATE_SERVER": origin.url, "MESH_TEST_SUCCESSOR_FAULT": fault,
                            "MESH_TEST_BUSY_PORT": str(busy_port)}
        with socket.socket() as reservation, socket.socket() as ssh_reservation:
            reservation.bind(("127.0.0.1", 0))
            ssh_reservation.bind(("127.0.0.1", 0))
            self.port = reservation.getsockname()[1]
            self.ssh_port = ssh_reservation.getsockname()[1]
        self.unit = Unit(root, self.binary, self.port, self.ssh_port, self.environment, assets, exhaust)
        self.terminal = None
        self.daemons = {}
        self.sessions = {}
        self.observed_exit = None

    def control(self, operation):
        return installed_native.control(self, operation)

    def running(self, expected, previous=0):
        try:
            pid = self.unit.manager.manager_pid()
            if not pid or pid == previous:
                return None
            reply = installed_native.control_for_peer(self, pid, "host.info")
            host = reply.get("host") if reply is not None else None
        except installed_clock.ClockExpired:
            raise
        except (OSError, RuntimeError):
            return None
        if host is None:
            return None
        self.daemons[pid] = installed_native.process_stamp(pid)
        if host["build"]["digest"] != expected["digest"] or not host.get("ready", True):
            return None
        require(host["build"]["version"] == expected["version"], "running service reported an unexpected tag")
        image = native_services.mapped_image(pid, self.binary)
        require(image["sha256"] == expected["digest"], "running service mapped unexpected executable bytes")
        return image

    def updated(self, expected, previous):
        if self.unit.linux:
            properties = self.unit.properties()
            if properties["ExecMainPID"] == str(previous) and properties["ExecMainCode"] == "1":
                self.observed_exit = int(properties["ExecMainStatus"])
        return self.running(expected, previous)

    def open(self, *arguments):
        with protected_cleanup():
            self.terminal = TERM.Terminal([str(self.binary), *arguments], self.client_environment, self.root,
                                          timeout=installed_clock.timeout(), stderr_path=self.root / "client.err")

    def seed(self):
        self.client_environment = installed_native.prepare_client(self)
        self.open(self.remote_id, "--", str(HELPERS / "window_shell.sh"))
        self.terminal.expect(TERM.PROMPT)
        reply = installed_native.control_when_slot_free(self, "session.list")
        if "sessions" not in reply:
            raise RuntimeError(f"session.list failed during fixture setup: {reply}")
        sessions = reply["sessions"]
        require(len(sessions) == 1, "fixture must own one live terminal session")
        self.session = sessions[0]["id"]
        identity = self.observe_session(self.state / "s" / self.session)
        self.sessions[self.session] = identity
        self.token = uuid.uuid4().hex
        self.terminal.send(f"mesh_fixture_value={self.token}\n")
        self.shell_roundtrip(identity["shell"])
        return identity

    def observe_session(self, directory):
        worker = installed_native.peer_pid(directory / "sock")
        shell = json.loads((directory / "meta.json").read_text())["pid"]
        worker_stamp, shell_stamp = map(installed_native.process_stamp, (worker, shell))
        require(worker_stamp and shell_stamp, "session worker and shell must both be live")
        return {"worker": worker, "workerBirth": worker_stamp, "shell": shell, "shellBirth": shell_stamp}

    def shell_roundtrip(self, shell):
        start = len(self.terminal.drain())
        self.terminal.send('printf "\\n__N8__%s:%s__END__\\n" "$$" "$mesh_fixture_value"\n')
        self.terminal.expect(f"__N8__{shell}:{self.token}__END__", since=start)

    def reattach(self, prior):
        current = self.observe_session(self.state / "s" / self.session)
        require(current == prior, "update replaced the original worker or shell")
        self.close_terminal()
        self.open(self.session)
        self.shell_roundtrip(current["shell"])
        require(self.observe_session(self.state / "s" / self.session) == prior,
                "fresh attachment reached a different worker or shell")
        return current

    def close_terminal(self):
        if self.terminal is not None:
            self.terminal.close()
            self.terminal = None

    def remember_sessions(self):
        for path in self.state.glob("s/*/sock"):
            if path.parent.name not in self.sessions:
                self.sessions[path.parent.name] = self.observe_session(path.parent)

    def remember_daemon(self):
        if not self.unit.registered or not self.unit.manager.exists():
            return
        pid = self.unit.manager.manager_pid()
        if pid and pid not in self.daemons:
            stamp = installed_native.process_stamp(pid)
            if stamp:
                self.daemons[pid] = stamp

    def signal_owned(self, pid, stamp, number):
        if stamp and installed_native.process_stamp(pid) == stamp:
            try:
                os.kill(pid, number)
            except ProcessLookupError:
                pass

    def stop_session(self, session, identity):
        worker, shell = identity["worker"], identity["shell"]
        path = self.state / "s" / session / "sock"
        try:
            reply = None
            if path.exists() and installed_native.peer_pid(path) == worker:
                reply = CONTROL.round_trip(str(path), {"type": "session.kill", "sessionId": session,
                    "requestId": CONTROL.request_id("signed-proof-cleanup")}, timeout=installed_clock.timeout(5))
            if reply and reply.get("type") == "ok":
                return
        except (OSError, RuntimeError):
            pass
        self.signal_owned(shell, identity["shellBirth"], signal.SIGKILL)
        self.signal_owned(worker, identity["workerBirth"], signal.SIGKILL)

    def stop_sessions(self):
        installed_native.cleanup_all(
            [lambda session=session, identity=identity: self.stop_session(session, identity)
             for session, identity in self.sessions.items()])

    def verify_stopped(self):
        pids = dict(self.daemons)
        for identity in self.sessions.values():
            pids[identity["worker"]] = identity["workerBirth"]
            pids[identity["shell"]] = identity["shellBirth"]
        for pid, stamp in pids.items():
            native_services.wait_for(lambda pid=pid, stamp=stamp: installed_native.process_stamp(pid) != stamp,
                                     f"owned process {pid} remains after teardown")

    def watchers(self):
        rows = native_services.command(["ps", "-axww", "-o", "pid=,command="]).stdout.splitlines()
        prefix = f"{self.binary}.previous update-watch "
        return [(int(row.split()[0]), "--supervise" in row) for row in rows
                if row.strip().split(None, 1)[-1].startswith(prefix)]

    def stop_watchers(self):
        for pid, _ in sorted(self.watchers(), key=lambda item: not item[1]):
            stamp = installed_native.process_stamp(pid)
            self.signal_owned(pid, stamp, signal.SIGKILL)
        native_services.wait_for(lambda: not self.watchers(), "owned update watchers remain after teardown")

    def stop_paused_daemon(self):
        for pid, stamp in self.daemons.items():
            if stopped(pid):
                self.signal_owned(pid, stamp, signal.SIGKILL)

    def close(self):
        installed_native.cleanup_all((self.close_terminal, self.remember_daemon, self.stop_watchers,
                                      self.stop_paused_daemon, self.unit.stop, self.remember_sessions,
                                      self.stop_sessions, self.unit.unregister, self.verify_stopped))

    @property
    def trial_file(self):
        return self.state / "update" / "trial.json"

    def trial(self, **expected):
        try:
            data = json.loads(self.trial_file.read_text())
        except FileNotFoundError:
            return None
        return data if all(data.get(key) == value for key, value in expected.items()) else None

    def pause_at(self, point):
        path = self.trial_file.parent / f"pause-{point}"
        path.parent.mkdir(mode=0o700, exist_ok=True)
        path.touch()
        return path

    def update(self):
        return installed_native.run_update_when_slot_free(self.binary, self.environment)

    def withhold_ssh_at_next_start(self):
        status = Path(self.environment["MESH_FAKE_TAILSCALE_STATUS"])
        staged = status.with_suffix(".next")
        shutil.copyfile(self.state / "without-ssh.json", staged)
        staged.replace(status)


def run_good(proof, origin, old, new, asset, files, record, first_hop):
    proof.unit.start()
    start = native_services.wait_for(lambda: proof.running(old), "bridge daemon did not become ready")
    native_services.wait_for(lambda: "/latest" in origin.observed(), "bridge did not poll the loopback origin")
    record["renderedUnitSHA256"] = digest(proof.unit.path)
    initial = proof.unit.properties() if proof.unit.linux else {}
    if proof.unit.linux:
        require(initial["Restart"] == "on-failure" and initial["KillMode"] == "process"
                and Path(initial["FragmentPath"]).resolve() == proof.unit.path,
                "systemd did not load the rendered bridge service with its production restart and kill policies")
    if not first_hop:
        session_owner.session_in_job(proof)
        record["sessionOutlivedJob"] = True
    terminal = proof.seed()
    record.update(bridge=start, bridgeService=initial, session=proof.session, before=terminal)
    marker = None if first_hop else proof.pause_at("trial-health")
    with nullcontext() if first_hop else shared_owner.across_update(proof, start["pid"], record):
        origin.publish(new["version"], files)
        record["updateResult"] = proof.update()
        record["successor"] = native_services.wait_for(lambda: proof.updated(new, start["pid"]),
                                                       "native manager did not start the signed successor")
    if marker is not None:
        record["result"] = wait_for_commit_with_unix_slot_occupied(proof, marker)
    record["exitStatus"] = proof.unit.exit_status(start["pid"], proof.observed_exit)
    require(record["exitStatus"] == 75, "native manager did not report the dedicated upgrade exit status")
    require(digest(proof.unit.path) == record["renderedUnitSHA256"], "update changed the installed service definition")
    if proof.unit.linux:
        successor = proof.unit.properties()
        require(int(successor["NRestarts"]) == int(initial["NRestarts"]) + 1,
                "systemd did not automatically restart the existing bridge service exactly once")
        record["successorService"] = successor
    prior = proof.binary.with_name("mesh.previous")
    require(digest(prior) == old["digest"], "previous executable does not match the bridge image")
    record["previousSHA256"] = digest(prior)
    if first_hop:
        require(proof.trial() is None, "the v0.1.360 updater does not create a trial")
    else:
        native_services.wait_for(lambda: proof.control("host.info").get("host", {}).get("update", {}).get("result")
                                 == "committed", "host.info lost trial result")
        inspect = native_services.command([str(proof.binary), "inspect", proof.remote_id, "--json"], proof.client_environment)
        require(json.loads(inspect.stdout)["data"]["host"]["update"]["result"] == "committed",
                "inspect did not report the live trial result")
    record["after"] = proof.reattach(terminal)
    record["freshReattachment"] = True
    requests = origin.observed()
    require(requests.count(f"/download/{new['version']}/{asset}") == 1,
            "updater did not fetch exactly one native successor asset")
    record["requests"] = requests


def reserve_ordinary_unix_slot(path):
    deadline_ns = installed_clock.parent_deadline(2)
    connection = socket.socket(socket.AF_UNIX)
    valid = False
    try:
        connection.settimeout(CONTROL.remaining_socket_time(deadline_ns))
        connection.connect(path)
        reply = CONTROL.round_trip_connection(
            connection, {"type": "host.info", "requestId": "hold-the-sole-slot"}, deadline_ns=deadline_ns
        )
        valid = reply["type"] == "host.info.result"
        return connection if valid else None
    finally:
        if not valid:
            connection.close()


def wait_for_commit_with_unix_slot_occupied(proof, marker):
    waiting = marker.with_suffix(".waiting")
    record = native_services.wait_for(lambda: proof.trial(phase="trial") if waiting.exists() else None,
                                      "the watcher did not acknowledge the fixture pause")
    path = str(proof.state / "daemon.sock")
    holder = native_services.wait_for(lambda: reserve_ordinary_unix_slot(path), "ordinary Unix slot never became free")
    with holder:
        capped = proof.control("host.info")
        require(capped["type"] == "error" and "connection cap (1)" in capped.get("message", ""),
                "fixture did not occupy the sole ordinary Unix connection slot")
        reply = CONTROL.round_trip(path, {"type": "host.info", "requestId": "update-watch"},
                                   timeout=installed_clock.timeout(2))
        require(reply.get("host", {}).get("ready") is True, "the watcher could not observe a full Unix socket")
        waiting.unlink()
        committed = native_services.wait_for(lambda: committed_trial(proof),
                                             "the trial did not commit while the Unix slot was occupied")
        require(committed["deadline"] != record["deadline"], "the watcher did not persist a deadline for the resumed trial")
        return committed


def committed_trial(proof):
    record = proof.trial()
    if not record or not record.get("result"):
        return None
    require(record["result"] == "committed",
            f"the held-slot trial ended in {record['result']}: {record.get('reason', '')}")
    return record


def stopped(pid):
    status = native_services.command(["ps", "-o", "state=", "-p", str(pid)], check=False)
    return status.stdout.strip().startswith("T")


def running_build(proof, digest_value, ready):
    try:
        info = proof.control("host.info")["host"]
    except (OSError, RuntimeError):
        return False
    return info["build"]["digest"] == digest_value and info.get("ready") is ready


def assert_installers_locked(proof, old, source):
    expected = old["digest"]
    blocked_tools = proof.root / "installer-tools"
    blocked_tools.mkdir()
    for name in ("systemctl", "loginctl", "launchctl"):
        tool = blocked_tools / name
        tool.write_text("#!/bin/sh\nprintf 'installer reached service manager\\n' >&2\nexit 99\n")
        tool.chmod(0o700)
    env = proof.environment | {"PATH": f"{blocked_tools}:{proof.environment['PATH']}"}
    command = [str(proof.binary), "install-locked", str(proof.binary), str(proof.state), expected, ""]
    script = ASSETS.parent / ("linux.sh" if proof.unit.linux else "darwin.sh")
    blocked = subprocess.run(command, env=env, input=script.read_text(), capture_output=True, text=True,
                             timeout=installed_clock.timeout(), check=False)
    require(blocked.returncode and "installation or update is in progress" in blocked.stderr,
            "the skipped-upload mesh add installer entered its service script during an active trial")
    local_install = native_services.command([str(source), "daemon", "install", "--yes"], env, check=False)
    require(local_install.returncode and "installation or update is in progress" in local_install.stderr,
            "mesh daemon install reached the service manager during an active trial")
    require(digest(proof.binary) == expected, "an installer changed the armed executable")


def await_paused_updater(proof, start):
    def ready():
        r = proof.trial(phase="armed")
        return r and r.get("watcherPid") and stopped(start["pid"])
    native_services.wait_for(ready, "the old daemon never paused after watcher acknowledgment")


def assert_rejected_tag(proof, origin, tag, asset):
    path = f"/download/{tag}/{asset}"
    before = origin.observed().count("/latest")
    for i in range(1, 3):
        proof.update()
        native_services.wait_for(lambda: origin.observed().count("/latest") >= before + i,
                                 "the restored daemon did not check the release again")
    require(origin.observed().count(path) == 1, "the restored daemon downloaded the rejected tag again")


def run_trial_case(proof, origin, old, new, asset, files, case, source, *, started=False):
    if case == "baseline-unready":
        return check_unready_baseline(proof, origin, old, new, files)
    if not started:
        proof.unit.start()
    start = native_services.wait_for(lambda: proof.running(old), "old daemon did not become ready")
    native_services.wait_for(lambda: "/latest" in origin.observed(), "old daemon did not poll the signed origin")
    terminal = proof.sessions[proof.session] if started else proof.seed()
    marker = None
    if case in {"paused-updater", "killed-updater"}:
        marker = proof.pause_at("armed")
    if case == "killed-watcher":
        marker = proof.pause_at("restored")
    if case == "lost-watch-tree":
        marker = proof.pause_at("rolling-back")
    origin.publish(new["version"], files)
    proof.update()
    if case in {"paused-updater", "killed-updater"}:
        return check_armed_case(proof, origin, old, new, start, terminal, marker, source, case)
    if case == "worker-protocol":
        native_services.wait_for(lambda: f"/download/{new['version']}/{asset}" in origin.observed(),
                                 "daemon did not fetch the incompatible asset")
        return check_incompatible(proof, old, terminal)
    if case == "missing-ssh":
        native_services.wait_for(lambda: running_build(proof, new["digest"], False),
                                 "successor did not answer Unix host.info with ready=false")
        with socket.create_connection(("127.0.0.1", proof.port), timeout=installed_clock.timeout(2)):
            pass
        with socket.socket() as not_listening:
            require(not_listening.connect_ex(("127.0.0.1", proof.ssh_port)) != 0,
                    "the supposedly missing SSH endpoint accepted a connection")
    if case == "hang":
        native_services.wait_for(lambda: fixture_pid(proof), "successor did not hang during startup")
    if case == "clean-exit":
        clean_pid = native_services.wait_for(lambda: fixture_pid(proof), "successor did not reach its SIGTERM handler")
        proof.signal_owned(clean_pid, installed_native.process_stamp(clean_pid), signal.SIGTERM)
        if proof.unit.linux:
            native_services.wait_for(lambda: proof.unit.properties()["ActiveState"] == "inactive",
                                     "systemd did not observe the clean exit")
    if case == "killed-watcher":
        kill_rolling_back_watcher(proof, marker, old)
    manual_log = ""
    if case == "lost-watch-tree":
        manual_log = recover_lost_watch_tree(proof, marker, new)
    hard_pid = assert_ignores_term(proof) if case == "hard-hang" else None
    if case == "bounded-restore":
        return check_bounded_restoration(proof, old, terminal)
    if case == "schema":
        result = native_services.wait_for(lambda: proof.trial(result="failed"), "schema trial did not fail")
        require(result["reason"] == "after_migration" and digest(proof.binary) == new["digest"],
                "schema-raising failure incorrectly restored the old binary")
        require(proof.observe_session(proof.state / "s" / proof.session) == terminal, "schema failure replaced a worker")
        return result
    result = native_services.wait_for(lambda: trial_finished(proof), "failed trial reached no terminal outcome")
    require(result["result"] == "rolled_back", f"failed trial ended with {result}: {manual_log}")
    if hard_pid and proof.unit.linux:
        require(any(f"Killing process {hard_pid} " in line and "SIGKILL" in line
                    for line in unit_journal(proof).splitlines()),
                "systemd did not have to kill the hung candidate")
    native_services.wait_for(lambda: proof.running(old, start["pid"]), "old image did not answer after rollback")
    require(digest(proof.binary.with_name("mesh.previous")) == old["digest"], "rollback consumed the recovery image")
    assert_rejected_tag(proof, origin, new["version"], asset)
    return {"result": result, "before": terminal, "after": proof.reattach(terminal), "freshReattachment": True}


def trial_finished(proof):
    info = proof.trial()
    return info if info and info.get("result") else None


def assert_ignores_term(proof):
    pid = native_services.wait_for(lambda: fixture_pid(proof), "hard-hang successor did not start")
    stamp = installed_native.process_stamp(pid)
    require(stamp, "hard-hang successor has no live process identity")
    proof.daemons[pid] = stamp
    proof.signal_owned(pid, stamp, signal.SIGTERM)
    native_services.wait_for(lambda: (proof.state / "fixture-ignored-term").exists(), "successor did not ignore TERM")
    require(installed_native.process_stamp(pid) == stamp, "hard-hang successor exited on TERM")
    return pid


def unit_journal(proof):
    return native_services.command(
        ["journalctl", "--user", "-u", proof.unit.name, "-o", "cat", "--no-pager"],
        proof.unit.manager.environment,
    ).stdout


def check_unready_baseline(proof, origin, old, new, files):
    proof.withhold_ssh_at_next_start()
    origin.publish(new["version"], files)
    proof.unit.start()
    native_services.wait_for(lambda: running_build(proof, old["digest"], False),
                             "expected real Unix host.info with SSH unavailable on the baseline")
    checked = native_services.command([str(proof.binary), "update"], proof.environment, check=False)
    require(checked.returncode and "restore its configured listeners" in checked.stderr,
            "an unready daemon accepted an update request")
    require(proof.trial() is None and digest(proof.binary) == old["digest"] and not origin.observed(),
            "the unready baseline polled or published a trial")
    return {"result": "baseline_not_ready"}


def check_bounded_restoration(proof, old, terminal):
    native_services.wait_for(lambda: proof.trial(phase="trial"), "no trial to interrupt with loss of SSH")
    proof.withhold_ssh_at_next_start()
    result = native_services.wait_for(lambda: proof.trial(result="failed", reason="restored_not_ready"),
                                      "unhealthy restoration did not reach a terminal result")
    native_services.wait_for(lambda: running_build(proof, old["digest"], False),
                             "restored daemon did not answer on Unix with SSH unavailable")
    native_services.wait_for(lambda: installer_lock_released(proof), "failed restoration kept the installer locked")
    allowed = subprocess.run([str(proof.binary), "install-locked", str(proof.binary), str(proof.state), ""],
                             env=proof.environment, input="exit 0\n", capture_output=True, text=True,
                             timeout=installed_clock.timeout(), check=False)
    require(allowed.returncode == 0, "the terminal failed restoration still blocked installation")
    require(proof.observe_session(proof.state / "s" / proof.session) == terminal, "failed restoration lost the worker")
    return result


def fixture_pid(proof):
    path = proof.state / "fixture-started"
    try:
        value = path.read_text()
    except FileNotFoundError:
        return None
    return int(value) if value else None


def paused_rolling_back(proof):
    def paused():
        r = proof.trial(phase="rolling_back")
        return r if r and stopped(r["watcherPid"]) else None
    record = native_services.wait_for(paused, "watcher did not pause during rollback")
    if proof.unit.linux:
        require("Start request repeated too quickly" in unit_journal(proof) and proof.unit.manager.manager_pid() == 0,
                "systemd did not refuse the candidate at the start limit")
    return record


def kill_rolling_back_watcher(proof, marker, old):
    record = paused_rolling_back(proof)
    require(digest(proof.binary) == old["digest"], "watcher paused before restoring the binary")
    require(any(supervisor for _, supervisor in proof.watchers()), "fixture lost the watch supervisor")
    pid = record["watcherPid"]
    marker.unlink()
    proof.signal_owned(pid, installed_native.process_stamp(pid), signal.SIGKILL)


def recover_lost_watch_tree(proof, marker, candidate):
    paused_rolling_back(proof)
    require(digest(proof.binary) == candidate["digest"], "candidate was already restored before manual recovery")
    proof.stop_watchers()
    marker.unlink()
    require(proof.trial(phase="rolling_back") is not None and installer_lock_released(proof),
            "lost tree did not leave an active record and free lock")
    environment = proof.environment.copy()
    if proof.unit.linux:
        bus = proof.unit.manager.environment
        environment.update({key: bus[key] for key in ("XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS")})
    return native_services.command([str(proof.binary.with_name("mesh.previous")), "update-watch", "--resume"],
                                   environment).stderr.strip()


def check_armed_case(proof, origin, old, new, start, terminal, marker, source, case):
    await_paused_updater(proof, start)
    assert_installers_locked(proof, old, source)
    # Multiple health samples elapse while the process is stopped. Liveness
    # comes from the inherited pipe, not from a short deadline or a PID test.
    end = time.monotonic() + 1
    while time.monotonic() < end:
        require(proof.trial(phase="armed") and digest(proof.binary) == old["digest"],
                "watcher cleared or swapped an armed trial with a live updater")
        time.sleep(0.05)
    marker.unlink()
    if case == "paused-updater":
        proof.signal_owned(start["pid"], proof.daemons[start["pid"]], signal.SIGCONT)
        result = native_services.wait_for(lambda: proof.trial(result="committed"), "resumed updater did not commit")
        native_services.wait_for(lambda: proof.running(new, start["pid"]), "resumed updater did not start the candidate")
        return {"result": result, "before": terminal, "after": proof.reattach(terminal)}
    origin.publish(old["version"], {})
    proof.signal_owned(start["pid"], proof.daemons[start["pid"]], signal.SIGKILL)
    native_services.wait_for(lambda: proof.trial() is None, "watcher did not clear the killed updater's armed trial")
    native_services.wait_for(lambda: proof.running(old, start["pid"]), "old image did not restart after the updater died")
    require(digest(proof.binary) == old["digest"], "killed updater changed the installed digest")
    return {"result": "armed_cleared", "before": terminal, "after": proof.reattach(terminal)}


def check_incompatible(proof, old, terminal):
    native_services.wait_for(lambda: installer_lock_released(proof), "incompatible check did not release the lock")
    require(proof.trial() is None and digest(proof.binary) == old["digest"],
            "incompatible candidate was activated")
    return {"result": "worker_protocol_refused", "before": terminal, "after": proof.reattach(terminal)}


def installer_lock_released(proof):
    with proof.binary.with_name("mesh.lock").open("rb") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return False
    return True


def create_root():
    default = "/work/tmp" if Path("/work").is_mount() and Path("/work/tmp").is_dir() else "/tmp"
    selected = Path(os.environ.get("MESH_SHORT_TMP", default)).absolute()
    installed_paths.require_mounted_drive(selected)
    base = selected.resolve(strict=True)
    installed_paths.require_mounted_drive(base)
    suffix = ".noindex" if sys.platform == "darwin" else ""
    return Path(tempfile.mkdtemp(prefix="ms-", suffix=suffix, dir=base))


def validate_socket_paths(root):
    longest = root / "state" / "s" / ("0" * 26) / "sock"
    maximum = 103 if sys.platform == "darwin" else 107
    require(len(os.fsencode(longest)) <= maximum, "fixture Unix socket path is too long; set a shorter MESH_SHORT_TMP")


def prove(source, target, key, public, record, assets=ASSETS, case="good", first_successor=None):
    old, new = binary_build(source), binary_build(target)
    require(old["platform"] == new["platform"] and version_order(old) < version_order(new),
            "successor must target the same native platform and have a higher stable version")
    fingerprint = hashlib.sha256(base64.b64decode(public, validate=True)).hexdigest()
    require(new.get("updateKey") == fingerprint, "successor does not report the embedded fixture key")
    if case not in {"first-hop", "killed-watcher", "lost-watch-tree", "hard-hang"}:
        require(old.get("updateKey") == fingerprint, "previous trial image does not report the embedded key")
    asset, files = signed_assets(target, new, key)
    root = create_root()
    clock = installed_clock.Clock()
    record.update(case=case, fromTag=old["version"], toTag=new["version"], platform=new["platform"])
    try:
        with clock.activate(watchdog=True):
            validate_socket_paths(root)
            with release_origin(old["version"]) as origin, socket.socket() as busy:
                busy.bind(("127.0.0.1", 0))
                busy.listen()
                first_hop = case == "first-hop"
                fault = "exit" if case in {"killed-watcher", "lost-watch-tree", "schema", "bounded-restore"} else case
                proof = Proof(root, source, origin, assets=assets, fault=fault,
                              exhaust=case in {"killed-watcher", "lost-watch-tree"}, busy_port=busy.getsockname()[1])
                record["unit"] = proof.unit.name
                try:
                    if first_hop or first_successor:
                        (proof.state / "mesh-update.pub").write_text(public + "\n")
                    if first_hop or case == "good":
                        run_good(proof, origin, old, new, asset, files, record, first_hop)
                    elif first_successor:
                        run_retained_unit(proof, origin, old, new, asset, files, source, first_successor, key, record, case)
                    else:
                        record["observation"] = run_trial_case(proof, origin, old, new, asset, files, case, source)
                except BaseException as error:
                    # Read the logs first: describe() runs on the case clock,
                    # which has already expired when the case failed by hanging.
                    for note in fixture_logs(root):
                        error.add_note(note)
                    try:
                        error.add_note(proof.unit.manager.describe())
                    except (OSError, RuntimeError, subprocess.SubprocessError) as unavailable:
                        error.add_note(f"service status unavailable: {unavailable!r}")
                    raise
                finally:
                    with protected_cleanup():
                        clock.begin_cleanup(final=True)
                        proof.close()
                        record["processesAndUnitRemoved"] = True
    finally:
        with protected_cleanup():
            shutil.rmtree(root)
            record["fixtureRootRemoved"] = not root.exists()


def fixture_logs(root):
    """Return the tail of every client, daemon and worker log a failed case left behind."""
    logs = sorted(root.glob("*.err")) + sorted(root.glob("*.log")) + sorted(root.glob("state/s/*/worker.log"))
    notes = []
    for path in logs:
        try:
            contents = path.read_bytes()[-16000:].decode(errors="replace")
        except OSError as error:
            contents = f"unreadable: {error}"
        notes.append(f"--- {path.relative_to(root)}\n{contents or '(empty)'}")
    return notes


def run_retained_unit(proof, origin, bridge, candidate, asset, files, source, first_successor, key, record, case):
    baseline = binary_build(first_successor)
    first_asset, first_files = signed_assets(first_successor, baseline, key)
    first = {}
    run_good(proof, origin, bridge, baseline, first_asset, first_files, first, first_hop=True)
    record["firstHop"] = first
    require("update-watch --resume" not in proof.unit.path.read_text(), "bridge unit unexpectedly starts a watcher")
    record["observation"] = run_trial_case(proof, origin, baseline, candidate, asset, files, case, source, started=True)
    require(digest(proof.unit.path) == first["renderedUnitSHA256"], "rollback rewrote the retained bridge unit")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--from", dest="bridge", type=lambda path: Path(path).resolve(strict=True),
                        help="use this v0.1.360 mesh_integration binary for the first-hop case")
    parser.add_argument("--to-tag", default=TO_TAG, help="successor release tag")
    parser.add_argument("--case", action="append", help="run only the named case (repeatable)")
    args = parser.parse_args()
    cases = args.case or ["first-hop", "good", "exit", "hang", "bind", "missing-ssh", "clean-exit", "killed-watcher",
                          "paused-updater", "killed-updater", "worker-protocol", "schema", "baseline-unready", "bounded-restore",
                          "lost-watch-tree", "hard-hang"]
    record = {"passed": False, "cases": []}
    try:
        with termination_cleanup(), tempfile.TemporaryDirectory(prefix="mesh-signed-builds-") as path:
            builds = Path(path)
            key, public = fixture_key(builds)
            target = build_fixture(builds, "successor", args.to_tag, public)
            baseline = build_fixture(builds, "from", FROM_TAG, public) if set(cases) - {"first-hop"} else None
            for case in cases:
                observed = {}
                record["cases"].append(observed)
                run_case(args, builds, key, public, baseline, target, observed, case)
        record["passed"] = True
    except BaseException as error:
        record["error"] = str(error)
        raise
    finally:
        print(json.dumps(record, indent=2), flush=True)


def run_case(args, builds, key, public, baseline, target, record, case):
    if case in {"first-hop", "killed-watcher", "lost-watch-tree", "hard-hang"}:
        source = builds / "bridge-source"
        if not source.is_dir():
            bridge_source(builds)
        bridge = args.bridge or builds / "bridge"
        if not bridge.exists():
            build_fixture(builds, "bridge", BRIDGE_TAG, source=source)
        require(binary_build(bridge)["version"] == BRIDGE_TAG, "first-hop fixture must use the published bridge tag")
        retained = None if case == "first-hop" else baseline
        prove(bridge, target, key, public, record, source / "scripts/install/assets", case, retained)
        return
    if case in {"worker-protocol", "schema"}:
        variant = "worker" if case == "worker-protocol" else "schema"
        target = build_fixture(builds, case, args.to_tag, public, compatibility=variant)
    prove(baseline, target, key, public, record, case=case)


if __name__ == "__main__":
    main()
