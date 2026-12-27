"""Hold two ordinary SSH commands across the real signed update, one in each direction."""
from contextlib import ExitStack, contextmanager
import json
import os
from pathlib import Path
import plistlib
import shutil
import signal
import socket
import subprocess
import uuid

from fixtures import installed_clock, installed_native, native_services

wait_for = native_services.wait_for
run = native_services.command
require = installed_native.terminal_module.require


def start(stack, argv, env):
    proc = subprocess.Popen(argv, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    stack.callback(stop, proc)
    return proc


def stop(proc):
    if proc.poll() is None:
        proc.kill()
    proc.communicate(timeout=installed_clock.timeout())


@contextmanager
def first_job(root, argv, env):
    manager = native_services.Manager(root)
    manager.label = "meshown" + uuid.uuid4().hex
    require(not manager.exists(), "caller job name already in use")
    job = ["/usr/bin/env", "-i", *(f"{k}={v}" for k, v in env.items()), *argv]
    unit = manager.label + ".slice"
    manager.started = True
    try:
        if manager.system == "Linux":
            run(["systemd-run", "--user", "--collect", "--expand-environment=no", "--service-type=exec", "--unit=" + manager.label,
                 "--slice=" + unit, *job], manager.environment)
        else:
            manager.plist.write_bytes(plistlib.dumps({"Label": manager.label, "ProgramArguments": job,
                "RunAtLoad": True, "StandardErrorPath": str(root / "caller.err")}))
            manager.launchctl("bootstrap", manager.domain, str(manager.plist))
        yield
    finally:
        if manager.system == "Linux":
            manager.systemctl("stop", unit, check=False)
        manager.close()


def peer(stack, proof):
    # Keep the other endpoint on its original binary throughout the update.
    root = proof.root
    binary, state, config = root / "peer", root / "peer-state", root / "peer-config"
    shutil.copy2(proof.binary, binary)
    env = proof.environment | {"MESH_STATE_DIR": str(state), "MESH_CONFIG_DIR": str(config)}
    run([str(binary), "device", "approve", "--allow-root", "--", proof.remote_id], env)
    with socket.socket() as reservation:
        reservation.bind(("127.0.0.1", 0))
        port = reservation.getsockname()[1]
    daemon = start(stack, [str(binary), "daemon", "--ssh-port", str(port)], env)
    wait_for(lambda: (state / "daemon.sock").exists() or daemon.poll() is not None, "peer daemon not ready")
    require(daemon.poll() is None, "peer daemon exited")
    host = installed_native.controls.round_trip(str(state / "daemon.sock"),
                                               {"type": "host.info", "requestId": "peer"})["host"]
    target = Path(proof.environment["MESH_CONFIG_DIR"]) / "hosts.json"
    target.write_text(json.dumps({"version": 1, "hosts": [{"id": host["id"], "meshIdentity": host["meshIdentity"],
        "addresses": ["127.0.0.1"], "endpoint": "ws://127.0.0.1:7777/mesh"}]}))
    target.chmod(0o600)
    return [str(proof.binary), "ssh", "-T", "--ssh-port", str(port), host["id"], "--"]


def hold(stack, prefix, env, marker):
    script = 'echo $$ >> "$1"; printf before; while ! test -f "$1.go"; do sleep 0.1; done; printf after'
    proc = start(stack, [*prefix, "/bin/sh", "-c", script, "sh", str(marker)], env)
    stack.callback(marker.with_suffix(".go").touch)
    wait_for(lambda: (marker.exists() and marker.stat().st_size) or proc.poll() is not None, "ordinary SSH command never ran")
    if proc.poll() is not None:
        raise RuntimeError(f"SSH command exited before release: {proc.communicate()}")
    return proc


def cleanup_helper(proof):
    for path in proof.state.glob("helper-*.json"):
        owner = json.loads(path.read_text())
        pid = owner["pid"]
        # A detached process can outlive the daemon. Check the unique fixture image before signalling.
        command = run(["ps", "-p", str(pid), "-o", "command="], check=False).stdout.strip()
        if not command.startswith(str(proof.binary) + " ssh-helper"):
            continue
        os.kill(pid, signal.SIGTERM)
        wait_for(lambda: not native_services.alive(pid), "fixture helper did not exit")


def check_owner(proof, pid):
    owners = [json.loads(path.read_text()) for path in proof.state.glob("helper-*.json")]
    require(len(owners) == 1, f"expected one shared helper, got {owners}")
    owner = owners[0]
    require(owner["parent"] == pid and not owner["caller"] and owner["limit"] != 127,
            f"helper inherited the initiating job's parent, environment or limits: {owner}")
    if proof.unit.linux:
        cgroup = Path(f"/proc/{owner['pid']}/cgroup")
        wait_for(lambda: "/app.slice/mesh-ssh-helper-" in cgroup.read_text(), "helper shares daemon OOM group")
    return owner


@contextmanager
def across_update(proof, pid, record):
    with ExitStack() as stack:
        stack.callback(cleanup_helper, proof)
        outbound = peer(stack, proof)
        first = proof.root / "first"
        job = ["/bin/sh", "-c", 'ulimit -n 127; exec "$@"', "sh", *outbound,
               "/bin/sh", "-c", 'echo ready > "$1"; exec sleep 120', "sh", str(first)]
        marker = proof.root / "outbound"
        with first_job(proof.root, job, proof.environment | {"MESH_TEST_CALLER": "yes"}):
            wait_for(first.exists, "first job did not run its SSH command")
            sibling = hold(stack, outbound, proof.environment, marker)
            record["helper"] = check_owner(proof, pid)
        inbound = [str(proof.binary), "ssh", "-T", "--ssh-port", str(proof.ssh_port), proof.remote_id, "--"]
        incoming = proof.root / "inbound"
        remote = hold(stack, inbound, proof.client_environment, incoming)
        request = incoming.read_text()
        command = int(request)
        require(not list((proof.root / "c").glob("ssh*")), "daemonless client started a shared process")
        yield
        marker.with_suffix(".go").touch()
        output = sibling.communicate(timeout=installed_clock.timeout())
        require((sibling.returncode, *output) == (0, b"beforeafter", b""), f"outbound command lost: {output}")
        remote.communicate(timeout=installed_clock.timeout())
        require(remote.returncode != 0 and incoming.read_text() == request, "destination restart hid loss or replayed")
        wait_for(lambda: not native_services.alive(command), "lost SSH connection left its command running")
        run([*inbound, "/usr/bin/true"], proof.client_environment)
        require(incoming.read_text() == request, "reconnection replayed an accepted request")
        record["sshContinuity"] = True
