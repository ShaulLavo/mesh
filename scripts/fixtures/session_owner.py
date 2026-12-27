"""Exercise a daemonless session started inside an expendable native job."""
import json
import os
import shlex
import sys

from fixtures import native_services
from fixtures.shared_owner import first_job, require, run, wait_for


def session_in_job(proof):
    root = proof.root
    state = root / "job-state"
    config = root / "job-config"
    env = proof.environment | {"MESH_STATE_DIR": str(state), "MESH_CONFIG_DIR": str(config)}
    if sys.platform == "linux":
        runtime = f"/run/user/{os.getuid()}"
        env.update(XDG_RUNTIME_DIR=runtime, DBUS_SESSION_BUS_ADDRESS="unix:path=" + runtime + "/bus")
    marker = root / "running"
    gate = root / "continue"
    after = root / "survived"
    shell = ('echo $$ > "$1"; while ! test -f "$2"; do sleep 0.1; done; '
             'echo $$ > "$3.tmp"; mv "$3.tmp" "$3"; exec sleep 120')
    argv = [str(proof.binary), "local", "--", "/bin/sh", "-c", shell, "sh", str(marker), str(gate), str(after)]
    # Keep stdin and the supervisor open until the test stops this exact job.
    job = ["/bin/sh", "-c", f"sleep 120 | {shlex.join(argv)}; exec sleep 120"]
    try:
        with first_job(root, job, env):
            wait_for(lambda: marker.exists() and marker.stat().st_size, "job did not create a local session")
            directory = wait_for(lambda: only_session(state), "local session did not publish")
            identity = proof.observe_session(directory)
            require(identity["shell"] == int(marker.read_text()), "unexpected worker command")
        gate.touch()
        wait_for(lambda: after.exists() or not native_services.alive(identity["shell"]), "session stopped responding")
        require(after.exists() and after.read_text() == marker.read_text(), "stopping the job killed its session")
        require(proof.observe_session(directory) == identity, "stopping the job replaced its session")
        if sys.platform == "linux":
            verify_scope(directory, identity)
            retry_refused_recovery(proof, state, env)
    finally:
        gate.touch(exist_ok=True)
        for path in state.glob("s/*/sock"):
            run([str(proof.binary), "kill", path.parent.name], env, check=False)
            wait_for(lambda: not path.exists(), "fixture session did not stop")


def verify_scope(directory, identity):
    for role in ("worker", "shell"):
        with open(f"/proc/{identity[role]}/cgroup") as groups:
            path = groups.read().strip()
        require(path.endswith(f"/app.slice/mesh-session-{directory.name}.scope"), f"{role} in {path}")


def only_session(state):
    sockets = list(state.glob("s/*/sock"))
    return sockets[0].parent if len(sockets) == 1 else None


def retry_refused_recovery(proof, state, env):
    sessions = state / "s"
    source = next(sessions / name for name in ("7K3D", "8H3Q") if not (sessions / name).exists())
    source.mkdir(mode=0o700)
    root = proof.root
    ran, finished = root / "runs", root / "finished"
    command = ["/bin/sh", "-c", 'echo once >> "$1"', "sh", str(ran)]
    (source / "meta.json").write_text(json.dumps({"id": source.name, "state": "interrupted",
                                                "cwd": str(root), "command": command}))
    reject = root / "reject"
    reject.mkdir()
    busctl = reject / "busctl"
    busctl.write_text("#!/bin/sh\nexit 1\n")
    busctl.chmod(0o700)
    recover = shlex.join([str(proof.binary), "recover", source.name, "--command", "--raw"])
    # Both attempts use the same saved recipe. A definite placement refusal
    # must leave the replacement reserved and the command untouched.
    script = f"""
        cd {shlex.quote(str(root))} || exit 1
        PATH="$PWD/reject:$PATH" {recover} > refused.log 2>&1
        if [ "$?" -ne 0 ] && ! test -f runs; then
            {recover} > retry.log 2>&1
        fi
        touch finished
        exec sleep 120
    """
    with first_job(root, ["/bin/sh", "-c", script], env):
        wait_for(finished.exists, "recovery did not finish after a placement refusal")
    require("outside the calling job" in (root / "refused.log").read_text(), "unsafe session launch was accepted")
    require(ran.exists() and ran.read_text() == "once\n", "retry lost or duplicated the command")
