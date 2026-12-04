#!/usr/bin/env python3
"""Bind terminal-hop evidence to the actual bridge executable and the pinned legacy epoch."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import resource
import signal
import subprocess
import tempfile


MAX_REPORT = 16 << 10


def limit_report():
    resource.setrlimit(resource.RLIMIT_FSIZE, (MAX_REPORT, MAX_REPORT))


def probe(binary, version, platform, environment=None):
    with tempfile.TemporaryFile() as output:
        subprocess.run([str(binary), "version", "--json"], env=environment, stdout=output,
                       stderr=subprocess.DEVNULL, check=True, timeout=10, preexec_fn=limit_report)
        output.seek(0)
        build = json.loads(output.read(MAX_REPORT))
    with binary.open("rb") as stream:
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
    if build.get("commit") != os.environ["MESH_BRIDGE_SOURCE"]:
        raise ValueError("terminal candidate does not come from the reserved bridge source")
    epoch_source = Path(__file__).resolve().parents[1] / "internal/update/host_reader_types.go"
    epoch, = re.findall(r"HostReaderEpoch\s+uint32\s*=\s*([1-9][0-9]*)", epoch_source.read_text())
    value = {"schema": 1, "epoch": int(epoch), "build": build, "terminalLegacyHop": True}
    expected_platform = dict(zip(("os", "arch"), platform.split("/"), strict=True))
    if build.get("version") != version or build.get("digest") != digest or build.get("platform") != expected_platform or build.get("modified") is not False:
        raise ValueError("candidate reader capabilities differ from the executing release artifact")
    return value


def main():
    signal.signal(signal.SIGTERM, terminate_run)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("version")
    parser.add_argument("platform")
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="mrc-", dir=os.environ.get("MESH_SHORT_TMP")) as temporary:
        root = Path(temporary)
        environment = {key: os.environ[key] for key in ("PATH", "TMPDIR", "LANG") if key in os.environ}
        environment.update(HOME=str(root), MESH_STATE_DIR=str(root / "state"), MESH_CONFIG_DIR=str(root / "config"))
        value = probe(args.binary, args.version, args.platform, environment)
    args.output.write_text(json.dumps(value, sort_keys=True) + "\n")


def terminate_run(signum, _frame):
    raise SystemExit(128 + signum)


if __name__ == "__main__":
    main()
