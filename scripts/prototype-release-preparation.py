"""Prepare and check read-only release inputs before the draft build."""
import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from fixtures import (
    draft_intake,
    installed_artifacts,
    release_documents,
    release_tool,
    release_version,
)

ROOT = Path(__file__).resolve().parents[1]
GORELEASER_VERSION = "2.18.0"
CASK = "homebrew/Casks/mesh.rb"
FILES = draft_intake.NAMES + (CASK,)
TOOLS = ("mesh-release-sign", "mesh-release-routes", "release-tool.json")
SHA = re.compile(r"[0-9a-f]{40}")
REPOSITORY = "ShaulLavo/mesh"
CI_WORKFLOW = REPOSITORY + "/.github/workflows/ci.yml@refs/heads/main"


def git(repo, *args):
    return subprocess.check_output(["git", "-C", repo, *args], text=True).strip()


def tag_parts(tag):
    parts = release_version.parts(tag)
    if parts is None:
        raise ValueError("expected a stable release version")
    return parts


def binding(args):
    if not SHA.fullmatch(args.source) or not SHA.fullmatch(args.previous_source):
        raise ValueError("source and predecessor must be exact commit SHAs")
    if tag_parts(args.version) <= tag_parts(args.previous_tag):
        raise ValueError("candidate version must advance its predecessor")
    return {"source": args.source, "version": args.version,
            "previousTag": args.previous_tag, "previousSource": args.previous_source}


def checkout(directory, source):
    git(ROOT, "clone", "--quiet", "--shared", "--no-tags", "--no-checkout", ".", str(directory))
    git(directory, "checkout", "--quiet", "--detach", source)


def file_hashes(directory, names):
    result = {}
    for name in names:
        path = directory / name
        if path.is_symlink() or not path.is_file():
            raise ValueError(f"expected a regular file at {name}")
        result[name] = release_tool.digest(path)
    return result


def binary_hash(archive, platform, expected, temporary):
    with tarfile.open(archive, "r:gz") as package:
        members = package.getmembers()
        if len(members) != 1 or members[0].name != "mesh" or not members[0].isfile():
            raise ValueError(f"{archive.name} must contain exactly one regular Mesh executable")
        if not members[0].mode & 0o100 or not 0 < members[0].size <= 128 << 20:
            raise ValueError(f"{archive.name} executable mode or size is invalid")
        with package.extractfile(members[0]) as image, temporary.open("wb") as stream:
            shutil.copyfileobj(image, stream)
    metadata = subprocess.check_output(["go", "version", "-m", temporary], text=True)
    system, arch = platform.split("/")
    lines = {line.strip() for line in metadata.splitlines()}
    required = {f"build\tGOOS={system}", f"build\tGOARCH={arch}", "build\tvcs.modified=false",
                f"build\tvcs.revision={expected['source']}", f"mod\tgithub.com/shaul/mesh\t{expected['version']}"}
    if not required <= lines:
        raise ValueError(f"{archive.name} differs from its source, version or platform")
    return release_tool.digest(temporary)


def package_inventory(dist, expected):
    files = file_hashes(dist, FILES)
    draft_intake.verify_checksums(dist, [{"name": name, "digest": "sha256:" + files[name]}
                                       for name in draft_intake.ARCHIVES.values()])
    cask = (dist / CASK).read_text()
    version = expected["version"]
    archive = draft_intake.ARCHIVES["darwin/arm64"]
    if (f'version "{version[1:]}"' not in cask
            or ("https://github.com/ShaulLavo/mesh/releases/download/v#{version}/" + archive) not in cask
            or f'sha256 "{files[archive]}"' not in cask):
        raise ValueError("Cask differs from the versioned Darwin archive")
    with tempfile.TemporaryDirectory(prefix="image-", dir=dist.parent) as scratch:
        binaries = {name: binary_hash(dist / name, platform, expected, Path(scratch) / "mesh")
                    for platform, name in draft_intake.ARCHIVES.items()}
    return {"files": files, "binaries": binaries}


def prepare_packages(work, output, expected, goreleaser, env):
    tool_version = subprocess.check_output([goreleaser, "--version"], env=env, text=True)
    if not re.search(rf"^GitVersion:[ \t]+{re.escape(GORELEASER_VERSION)}$", tool_version, re.MULTILINE):
        raise ValueError(f"package control requires GoReleaser {GORELEASER_VERSION}")
    checkout(work, expected["source"])
    git(work, "tag", expected["previousTag"], expected["previousSource"])
    git(work, "-c", "user.name=Mesh preparation", "-c", "user.email=mesh@invalid",
        "tag", "--no-sign", "-a", expected["version"], "HEAD", "-m", "Local prospective version")
    package_env = env | {"GITHUB_TOKEN": "unused-local-placeholder",
                         "GORELEASER_CURRENT_TAG": expected["version"],
                         "GORELEASER_PREVIOUS_TAG": expected["previousTag"]}
    subprocess.run([goreleaser, "release", "--clean", "--skip=publish"], cwd=work, env=package_env, check=True)
    for name in FILES:
        destination = output / name
        destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.move(work / "dist" / name, destination)
    return package_inventory(output, expected)


def history_binding(directory, expected):
    inventory = directory / "history.json"
    history = json.loads(inventory.read_bytes())
    previous = release_documents.historical_manifest(history, directory / "documents", expected["previousTag"])
    if previous["commit"] != expected["previousSource"]:
        raise ValueError("published predecessor manifest names a different source")
    return {"inventorySha256": release_tool.digest(inventory), "releaseCount": len(history)}


def prepare_history(work, output, expected, env, token, cache):
    # A tag changes Go's embedded module version even when the source tree is identical.
    checkout(work, expected["source"])
    target = release_tool.native_target()
    platform = f"{target['os']}/{target['arch']}"
    tools = output / "tools"
    run = env.get("GITHUB_RUN_ID", "1")
    env = env | {"MESH_RELEASE_TOOL_SOURCE": expected["source"], "GITHUB_RUN_ID": run,
                 "MESH_RELEASE_TOOL_RUN": run, "MESH_RELEASE_TOOL_ROLE": "source"}
    subprocess.run(["scripts/build-source-release-tools.sh", tools, platform], cwd=work, env=env, check=True)
    tool_dir = tools / platform.replace("/", "-")
    result = {"tools": file_hashes(tool_dir, TOOLS)}
    if token is None:
        return result
    tool = tool_dir / "mesh-release-sign"
    history = output / "history"
    env |= {"MESH_RELEASE_TOOL": str(tool), "MESH_RELEASE_TRUST_CACHE": str(history / "trust"), "GH_TOKEN": token}
    history.mkdir()
    for _ in range(4):
        status = subprocess.run([tool, "refresh", env["MESH_RELEASE_TRUST_CACHE"]], cwd=work, env=env, check=False).returncode
        if status != 75:
            break
    if status:
        raise ValueError(f"history trust refresh failed with status {status}")
    subprocess.run([sys.executable, "scripts/acquire-release-history.py", history / "documents",
                    cache or history / "cache", history / "history.json"], cwd=work, env=env, check=True)
    return result | {"history": history_binding(history, expected)}


def timed(function, *args):
    start = time.monotonic()
    value = function(*args)
    return value, round(time.monotonic() - start, 2)


def prepare(args, expected):
    token = None if args.skip_history else os.environ.get("GH_TOKEN")
    if not (args.skip_history or token):
        raise ValueError("live history requires an explicit read-only GH_TOKEN")
    if git(ROOT, "rev-parse", f"refs/tags/{args.previous_tag}^{{commit}}") != args.previous_source:
        raise ValueError("local predecessor tag differs from the expected source")
    git(ROOT, "merge-base", "--is-ancestor", args.previous_source, args.source)
    if args.previous_source == args.source:
        raise ValueError("candidate source must follow its predecessor")
    env = {key: value for key, value in os.environ.items() if key not in
           ("GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN")}
    env |= {"GOTOOLCHAIN": "local", "PYTHONDONTWRITEBYTECODE": "1"}
    args.directory.mkdir()
    start = time.monotonic()
    with tempfile.TemporaryDirectory(prefix="checkout-", dir=args.directory) as temporary, ThreadPoolExecutor(2) as pool:
        scratch = Path(temporary)
        package_job = pool.submit(timed, prepare_packages, scratch / "package", args.directory / "dist",
                                  expected, args.goreleaser, env)
        history_job = pool.submit(timed, prepare_history, scratch / "history", args.directory, expected,
                                  env, token, args.cache)
        packages, package_time = package_job.result()
        history, history_time = history_job.result()
    result = {"binding": expected, "packages": packages, **history,
              "seconds": {"packages": package_time, "toolsAndHistory": history_time,
                          "elapsed": round(time.monotonic() - start, 2)}}
    (args.directory / "preparation.json").write_text(json.dumps(result, indent=2) + "\n")
    return result


def compare(args, expected):
    root = args.directory
    saved = json.loads((root / "preparation.json").read_bytes())
    before = saved["binding"]
    if package_inventory(root / "dist", before) != saved["packages"]:
        raise ValueError("staged candidate differs from the prepared archive or executable bytes")
    tool_dir, = (root / "tools").iterdir()
    if file_hashes(tool_dir, TOOLS) != saved["tools"]:
        raise ValueError("staged source tools differ from the prepared bytes")
    if "history" in saved and history_binding(root / "history", before) != saved["history"]:
        raise ValueError("staged history inventory differs from the acquired bytes")
    same_source = before["source"] == expected["source"]
    same_candidate = same_source and before["version"] == expected["version"]
    result = {"sourceToolsMatch": same_source, "candidateIdentityMatches": same_candidate,
              "predecessorMatches": all(before[key] == expected[key] for key in ("previousTag", "previousSource"))}
    if args.writer_dist is not None:
        result["writerPackagesMatch"] = same_candidate and (
            package_inventory(args.writer_dist, expected) == saved["packages"])
    return result


def producer(source):
    context = {"GITHUB_REPOSITORY": REPOSITORY, "GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/main",
               "GITHUB_WORKFLOW_REF": CI_WORKFLOW, "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_SHA": source}
    if not SHA.fullmatch(source) or any(os.environ.get(name) != value for name, value in context.items()):
        raise ValueError("release preparation requires the hosted Mesh main push for this exact source")
    run = int(os.environ["GITHUB_RUN_ID"])
    attempt = int(os.environ["GITHUB_RUN_ATTEMPT"])
    if run <= 0 or attempt <= 0:
        raise ValueError("release preparation requires the exact workflow run and attempt")
    return {"source": source, "run": run, "attempt": attempt}


def published_pin(release, tag, source):
    if (release.get("tag_name") != tag or release.get("target_commitish") != source
            or release.get("draft") is not False or release.get("prerelease") is not False
            or type(release.get("id")) is not int or release["id"] <= 0):
        raise ValueError("published history differs from the expected predecessor")
    assets = [item for item in release["assets"] if item["name"] in release_documents.PHYSICAL]
    if sorted(item["name"] for item in assets) != sorted(release_documents.PHYSICAL):
        raise ValueError("published predecessor is missing its signed metadata assets")
    for item in assets:
        draft_intake.validate_asset(item)
    fields = ("id", "size", "digest")
    return {"release": release["id"], "assets": {item["name"]: {key: item[key] for key in fields} for item in assets}}


def latest():
    return installed_artifacts.api(f"repos/{REPOSITORY}/releases/latest")


def propose(args):
    maker = producer(args.source)
    if git(ROOT, "rev-parse", "HEAD") != args.source:
        raise ValueError("release preparation requires the exact checked-out source")
    if git(ROOT, "diff-tree", "--no-commit-id", "--name-only", "-r", args.source) == "Casks/mesh.rb":
        raise ValueError("a Cask-only update has no candidate package")
    release = latest()
    args.previous_tag = release["tag_name"]
    args.previous_source = release["target_commitish"]
    pin = published_pin(release, args.previous_tag, args.previous_source)
    tags = git(ROOT, "for-each-ref", "--format=%(refname:short)%09%(*objectname)%09%(objectname)", "refs/tags")
    args.version = release_version.version(args.source, args.previous_tag, tags.splitlines())
    args.skip_history = False
    expected = binding(args)
    result = prepare(args, expected)
    snapshot = args.directory / "history/documents" / (args.previous_tag + ".physical.json")
    history = json.loads(snapshot.read_bytes())
    if published_pin(history, args.previous_tag, args.previous_source) != pin:
        raise ValueError("published predecessor changed during release preparation")
    (args.directory / "tools/linux-amd64/producer.json").write_text(json.dumps(maker) + "\n")
    result.update(producer=maker, predecessor=pin)
    (args.directory / "preparation.json").write_text(json.dumps(result, indent=2) + "\n")
    return result


def reuse_packages(args, expected):
    maker = producer(expected["source"])
    staged = args.directory
    saved = json.loads((staged / "preparation.json").read_bytes())
    if saved["producer"] != maker or saved["binding"] != expected:
        raise ValueError("prepared packages belong to another producer or reservation")
    previous_tag, previous_source = expected["previousTag"], expected["previousSource"]
    if published_pin(latest(), previous_tag, previous_source) != saved["predecessor"]:
        raise ValueError("published predecessor metadata changed after preparation")
    if package_inventory(staged / "dist", expected) != saved["packages"]:
        raise ValueError("prepared package archive or executable bytes changed")
    (staged / "dist").rename(args.destination)


def reuse_tools(args):
    maker = producer(args.source)
    staged = args.directory
    if {path.name for path in staged.iterdir()} != {*TOOLS, "producer.json"}:
        raise ValueError("prepared source tools have an unexpected inventory")
    if json.loads((staged / "producer.json").read_bytes()) != maker:
        raise ValueError("prepared source tools belong to another producer")
    for name in TOOLS:
        if (staged / name).is_symlink() or not (staged / name).is_file():
            raise ValueError("prepared source tool must be a regular file")
    for name in TOOLS[:2]:
        (staged / name).chmod(0o755)
    release_tool.verify(staged, args.source, maker["run"], "source")
    record = json.loads((staged / "release-tool.json").read_bytes())
    if set(record["companions"]) != {"mesh-release-routes"}:
        raise ValueError("prepared source tools require the pinned route tool")
    (staged / "producer.json").unlink()
    staged.rename(args.destination)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="operation", required=True)
    for operation in ("prepare", "compare", "propose", "reuse-packages", "reuse-tools"):
        command = commands.add_parser(operation)
        command.add_argument("directory", type=lambda value: Path(value).absolute())
        command.add_argument("source")
        if operation in ("reuse-packages", "reuse-tools"):
            command.add_argument("destination", type=Path)
        if operation in ("propose", "reuse-tools"):
            continue
        command.add_argument("version")
        command.add_argument("previous_tag")
        command.add_argument("previous_source")
    for operation in ("prepare", "propose"):
        commands.choices[operation].add_argument("--goreleaser", default="goreleaser")
        commands.choices[operation].add_argument("--cache", type=lambda value: Path(value).absolute())
    commands.choices["prepare"].add_argument("--skip-history", action="store_true",
                                             help="run only the local package and tool control")
    commands.choices["compare"].add_argument("--writer-dist", type=Path,
                                             help="compare with an independent local build")
    args = parser.parse_args()
    if args.operation == "reuse-tools":
        reuse_tools(args)
        return
    if args.operation == "reuse-packages":
        reuse_packages(args, binding(args))
        return
    if args.operation == "propose":
        result = propose(args)
    else:
        execute = prepare if args.operation == "prepare" else compare
        result = execute(args, binding(args))
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
