#!/usr/bin/env python3
"""Prove that a signed successor restarts an installed daemon through its native manager."""
import argparse
import base64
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
import uuid
from contextlib import contextmanager
from pathlib import Path
from xml.sax.saxutils import escape

# Keep imports of local fixture modules from leaving cache files in the checkout.
sys.dont_write_bytecode = True

from fixtures import installed_clock, installed_native, installed_paths, native_services  # noqa: E402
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


def signed_assets(path, build):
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
    signer = REPO / "scripts/fixtures/signed-successor-signer/main.go"
    encoded = subprocess.run(["go", "run", str(signer)], input=manifest, capture_output=True,
                             check=True, timeout=installed_clock.timeout()).stdout
    public, signature = encoded.split()
    asset = "mesh-" + "-".join(platform)
    return public, asset, {asset: path, "mesh-update-v2.json": manifest,
                           "mesh-update-v2.sig": base64.b64decode(signature, validate=True)}


class Unit:
    def __init__(self, root, binary, port, environment):
        self.manager = native_services.Manager(root)
        self.manager.label = "mesh-signed-proof-" + uuid.uuid4().hex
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
        rendered = (ASSETS / asset).read_text()
        replacements = {"BINARY": str(binary), "BINARY_DIR": str(binary.parent), "PORT": str(port),
                        "SSH_PORT": "0", "WEBSOCKET_PATH": "/mesh", "STDOUT": str(root / "daemon.log"),
                        "STDERR": str(root / "daemon.err")}
        for key, value in replacements.items():
            rendered = rendered.replace(f"@MESH_{key}@", value if self.linux else escape(value))
        require("@MESH_" not in rendered, "production service asset contains an unresolved token")
        if self.linux:
            self.render_systemd(rendered, environment)
        else:
            self.render_launchd(rendered, environment)

    def render_systemd(self, rendered, environment):
        runtime = Path(self.manager.environment["XDG_RUNTIME_DIR"]) / "systemd/user"
        self.link = runtime / self.name
        lines = ["Environment=" + json.dumps(f"{key}={value}") for key, value in environment.items()]
        self.path.write_text(rendered + "\n[Service]\n" + "\n".join(lines) + "\n")

    def render_launchd(self, rendered, environment):
        plist = plistlib.loads(rendered.encode())
        plist["Label"] = self.manager.label
        plist["EnvironmentVariables"].update(environment)
        require(plist["KeepAlive"] is True and plist["AbandonProcessGroup"] is True,
                "launchd asset must restart the daemon and preserve detached workers")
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
                   "ActiveState", "FragmentPath"]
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
    def __init__(self, root, source, origin):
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
        status.write_text(json.dumps({"BackendState": "Running", "Self": {"DNSName": "installed.fixture.test.",
            "HostName": "installed", "TailscaleIPs": ["127.0.0.1"], "Online": True}, "Peer": {}}))
        self.environment = {"HOME": str(self.home), "PATH": str(tools) + ":/usr/local/bin:/usr/bin:/bin",
                            "MESH_STATE_DIR": str(self.state), "MESH_CONFIG_DIR": str(config),
                            "MESH_FAKE_TAILSCALE_STATUS": str(status), "TERM": "xterm-256color", "NO_COLOR": "1",
                            "SHELL": str(HELPERS / "window_shell.sh"), "NO_PROXY": "127.0.0.1",
                            "MESH_TEST_SIGNED_UPDATE_SERVER": origin.url}
        with socket.socket() as reservation:
            reservation.bind(("127.0.0.1", 0))
            self.port = reservation.getsockname()[1]
        self.unit = Unit(root, self.binary, self.port, self.environment)
        self.terminal = None
        self.daemons = {}
        self.sessions = {}
        self.observed_exit = None

    def control(self, operation):
        return installed_native.Installation.control(self, operation)

    def running(self, expected, previous=0):
        try:
            pid = self.unit.manager.manager_pid()
            if not pid or pid == previous or installed_native.peer_pid(self.state / "daemon.sock") != pid:
                return None
            host = self.control("host.info")["host"]
        except (OSError, RuntimeError):
            return None
        self.daemons[pid] = installed_native.process_stamp(pid)
        require(host["build"]["version"] == expected["version"] and host["build"]["digest"] == expected["digest"],
                "running service reported a different release build")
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
        self.client_environment = installed_native.Installation.prepare_client(self)
        self.open(self.remote_id, "--", str(HELPERS / "window_shell.sh"))
        self.terminal.expect(TERM.PROMPT)
        sessions = self.control("session.list")["sessions"]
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

    def close(self):
        installed_native.cleanup_all((self.close_terminal, self.remember_daemon, self.unit.stop, self.remember_sessions,
                                      self.stop_sessions, self.unit.unregister, self.verify_stopped))


def run(proof, origin, old, new, asset, files, record):
    proof.unit.start()
    start = native_services.wait_for(lambda: proof.running(old), "bridge daemon did not become ready")
    native_services.wait_for(lambda: "/latest" in origin.observed(), "bridge did not poll the loopback origin")
    record["renderedUnitSHA256"] = digest(proof.unit.path)
    initial = proof.unit.properties() if proof.unit.linux else {}
    if proof.unit.linux:
        require(initial["Restart"] == "on-failure" and initial["KillMode"] == "process"
                and Path(initial["FragmentPath"]).resolve() == proof.unit.path,
                "systemd did not load the rendered bridge service with its production restart and kill policies")
    terminal = proof.seed()
    record.update(bridge=start, bridgeService=initial, session=proof.session, before=terminal)
    origin.publish(new["version"], files)
    update = native_services.command([str(proof.binary), "update"], proof.environment)
    record["updateResult"] = update.stdout.strip()
    record["successor"] = native_services.wait_for(lambda: proof.updated(new, start["pid"]),
                                                   "native manager did not start the signed successor")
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
    record["after"] = proof.reattach(terminal)
    record["freshReattachment"] = True
    requests = origin.observed()
    require(requests.count(f"/download/{new['version']}/{asset}") == 1,
            "updater did not fetch exactly one native successor asset")
    record["requests"] = requests


def with_native_service(proof, origin, old, new, public, asset, files, record, clock):
    record["unit"] = proof.unit.name
    try:
        (proof.state / "mesh-update.pub").write_bytes(public + b"\n")
        run(proof, origin, old, new, asset, files, record)
    except BaseException as error:
        error.add_note(proof.unit.manager.describe())
        raise
    finally:
        with protected_cleanup():
            clock.begin_cleanup(final=True)
            proof.close()
            record["processesAndUnitRemoved"] = True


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


def prove(args, old, new, record, clock):
    public, asset, files = signed_assets(args.successor, new)
    root = create_root()
    record["fixtureRoot"] = str(root)
    try:
        validate_socket_paths(root)
        with release_origin(old["version"]) as origin:
            proof = Proof(root, args.bridge, origin)
            with_native_service(proof, origin, old, new, public, asset, files, record, clock)
    finally:
        with protected_cleanup():
            shutil.rmtree(root)
            require(not root.exists(), "fixture root remains after teardown")
            record["fixtureRootRemoved"] = True


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bridge", type=lambda path: Path(path).resolve(strict=True))
    parser.add_argument("successor", type=lambda path: Path(path).resolve(strict=True))
    args = parser.parse_args()
    record = {"passed": False}
    clock = installed_clock.Clock({"mode": "signed-successor"}, hang_seconds=180)
    try:
        with termination_cleanup(), clock.activate(watchdog=True):
            old, new = binary_build(args.bridge), binary_build(args.successor)
            require(old["platform"] == new["platform"] and version_order(old) < version_order(new),
                    "successor must target the same native platform and have a higher stable version")
            record.update(platform=new["platform"], bridgeTag=old["version"], successorTag=new["version"])
            prove(args, old, new, record, clock)
        record["passed"] = True
    except BaseException as error:
        record["error"] = str(error)
        raise
    finally:
        print(json.dumps(record, indent=2), flush=True)


if __name__ == "__main__":
    main()
