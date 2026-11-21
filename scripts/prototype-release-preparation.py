"""Prepare and check read-only release inputs before the draft build."""
import argparse
import importlib
import json
import os
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
import zipfile
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from fixtures import (
    draft_intake,
    installed_artifacts,
    installed_storage,
    release_documents,
    release_tool,
)

ROOT = Path(__file__).resolve().parents[1]
GORELEASER_VERSION = "2.18.0"
CASK = "homebrew/Casks/mesh.rb"
FILES = draft_intake.NAMES + (CASK,)
TOOLS = ("mesh-release-sign", "mesh-release-routes", "release-tool.json")
SHA = re.compile(r"[0-9a-f]{40}")
TAG = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
REPOSITORY = "ShaulLavo/mesh"
ACTIONS = f"repos/{REPOSITORY}/actions"
WORKFLOW = ".github/workflows/qualify-publication.yml"
QUALIFICATION_JOB = "Prepare read-only release inputs"
UPLOAD_STEP = "Upload release input qualification"
TOOL_PATH = "tools/linux-amd64"
ARTIFACT_FILES = {"preparation.json", *("dist/" + name for name in FILES), *(TOOL_PATH + "/" + name for name in TOOLS)}
MAX_ARTIFACT = 512 << 20


def git(repo, *args):
    return subprocess.check_output(["git", "-C", repo, *args], text=True).strip()


def tag_parts(tag):
    match = TAG.fullmatch(tag)
    if match is None:
        raise ValueError("expected a stable release version")
    return tuple(map(int, match.groups()))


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
        member = package.next()
        if member is None or member.name != "mesh" or not member.isfile():
            raise ValueError(f"{archive.name} must contain exactly one regular Mesh executable")
        if not member.mode & 0o100 or not 0 < member.size <= 128 << 20:
            raise ValueError(f"{archive.name} executable mode or size is invalid")
        with package.extractfile(member) as image, temporary.open("wb") as stream:
            shutil.copyfileobj(image, stream)
        if package.next() is not None:
            raise ValueError(f"{archive.name} must contain exactly one regular Mesh executable")
    metadata = subprocess.check_output(["go", "version", "-m", temporary], text=True)
    system, arch = platform.split("/")
    lines = [line.strip() for line in metadata.splitlines()]
    required = {"path\t": "github.com/shaul/mesh/cmd/mesh",
                "build\tGOOS=": system, "build\tGOARCH=": arch, "build\tCGO_ENABLED=": "0",
                "build\t-trimpath=": "true", "build\t-buildmode=": "exe",
                "build\tvcs.revision=": expected["source"], "build\tvcs.modified=": "false"}
    mismatches = [key.rstrip("=\t") for key, value in required.items()
                  if [line for line in lines if line.startswith(key)] != [key + value]]
    if mismatches:
        raise ValueError(f"{archive.name} has unexpected build metadata for {', '.join(mismatches)}")
    versions = [line.removeprefix("mod\tgithub.com/shaul/mesh\t") for line in lines
                if line.startswith("mod\tgithub.com/shaul/mesh\t")]
    version = re.escape(expected["version"])
    pseudo = rf"{version}-0\.\d{{14}}-{expected['source'][:12]}"
    if len(versions) != 1 or not re.fullmatch(rf"{version}|{pseudo}", versions[0]):
        raise ValueError(f"{archive.name} has an unexpected Go module version")
    return release_tool.digest(temporary)


def cask_reference(cask, expected, digest):
    original = subprocess.check_output(["git", "-C", ROOT, "show", expected["source"] + ":Casks/mesh.rb"])
    version_line = rb'(?m)^( +version )"\d+\.\d+\.\d+"$'
    digest_line = rb'(?m)^( +sha256 )"[a-f0-9]{64}"$'
    rendered, version_count = re.subn(version_line, rb'\g<1>"' + expected["version"][1:].encode() + b'"', original)
    rendered, digest_count = re.subn(digest_line, rb'\g<1>"' + digest.encode() + b'"', rendered)
    if (version_count, digest_count) != (1, 1) or cask.read_bytes() != rendered:
        raise ValueError("Cask differs from the checked-in Cask with the exact version and Darwin checksum")


def package_inventory(dist, expected):
    directories = {"homebrew", "homebrew/Casks"}
    paths = {path.relative_to(dist).as_posix(): path for path in dist.rglob("*")}
    if set(paths) != set(FILES) | directories or any(paths[name].is_symlink() or not paths[name].is_dir() for name in directories):
        raise ValueError("prepared distribution has an unexpected file inventory")
    files = file_hashes(dist, FILES)
    archive = draft_intake.ARCHIVES["darwin/arm64"]
    cask_reference(dist / CASK, expected, files[archive])
    with tempfile.TemporaryDirectory(prefix="image-", dir=dist.parent) as scratch:
        binaries = {name: binary_hash(dist / name, platform, expected, Path(scratch) / "mesh")
                    for platform, name in draft_intake.ARCHIVES.items()}
    subprocess.run([ROOT / "scripts/check-packaging.sh", "--dist-only", dist], check=True, stdout=sys.stderr)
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
    ref = os.environ.get("GITHUB_REF", "")
    context = {"GITHUB_REPOSITORY": REPOSITORY, "GITHUB_EVENT_NAME": "workflow_dispatch",
               "GITHUB_WORKFLOW_REF": f"{REPOSITORY}/{WORKFLOW}@{ref}",
               "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_SHA": source}
    if not SHA.fullmatch(source) or any(os.environ.get(name) != value for name, value in context.items()):
        raise ValueError("qualification requires the hosted Mesh opt-in workflow for this exact source")
    if not ref.startswith("refs/heads/") or release_tool.native_target() != {"os": "linux", "arch": "amd64"}:
        raise ValueError("qualification producer requires an owned branch on Linux AMD64")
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


def qualify(args):
    maker = producer(args.source)
    if git(ROOT, "rev-parse", "HEAD") != args.source:
        raise ValueError("qualification requires the exact checked-out source")
    release = latest()
    args.previous_tag = release["tag_name"]
    args.previous_source = release["target_commitish"]
    pin = published_pin(release, args.previous_tag, args.previous_source)
    args.skip_history = True
    args.cache = None
    result = prepare(args, binding(args))
    result.update(producer=maker, predecessor=pin)
    (args.directory / "preparation.json").write_text(json.dumps(result, indent=2) + "\n")
    return result


def artifact_pin(args):
    qualification = importlib.import_module("qualify-publication")
    run, attempt = args.run, args.attempt
    metadata = installed_artifacts.api(f"{ACTIONS}/runs/{run}")
    branch = metadata["head_branch"]
    paths = (WORKFLOW, f"{WORKFLOW}@{branch}", f"{WORKFLOW}@refs/heads/{branch}")
    if (metadata["id"] != run or metadata["run_attempt"] != attempt
            or metadata["head_repository"]["full_name"] != REPOSITORY or metadata["head_sha"] != args.source
            or not branch or metadata["path"] not in paths or metadata["event"] != "workflow_dispatch"
            or (metadata["status"], metadata["conclusion"]) != ("completed", "success")):
        raise ValueError("qualification run differs from the exact successful producer source or attempt")
    item = installed_artifacts.api(f"{ACTIONS}/artifacts/{args.artifact_id}")
    name = f"release-preparation-attempt-{attempt}"
    pin = {"id": args.artifact_id, "digest": args.artifact_digest, "size": item["size_in_bytes"]}
    installed_artifacts.require_archive_pin(pin)
    if pin["size"] > MAX_ARTIFACT:
        raise ValueError("qualification artifact exceeds its archive bound")
    qualification.check_artifact(name, pin, run, item)
    jobs = installed_artifacts.pages(f"{ACTIONS}/runs/{run}/attempts/{attempt}/jobs", "jobs")
    active = [job for job in jobs if job["conclusion"] != "skipped"]
    if len(active) != 1:
        raise ValueError("qualification requires exactly one executed job in its producer attempt")
    job = qualification.successful_producer(name, active, attempt, item["created_at"], (QUALIFICATION_JOB,))
    if (job["name"], job["run_id"], job["head_sha"]) != (QUALIFICATION_JOB, run, args.source):
        raise ValueError("qualification producer job differs from the exact source or run")
    steps = [step for step in job["steps"] if (step["name"], step["status"], step["conclusion"])
             == (UPLOAD_STEP, "completed", "success")]
    stamp = qualification.timestamp(item["created_at"])
    if len(steps) != 1 or not qualification.timestamp(steps[0]["started_at"]) <= stamp <= qualification.timestamp(steps[0]["completed_at"]):
        raise ValueError("qualification artifact was not created during its successful upload step")
    return pin


def extract_qualification(archive, staged):
    with zipfile.ZipFile(archive) as package:
        entries = package.infolist()
        if len(entries) != len(ARTIFACT_FILES) or {item.filename for item in entries} != ARTIFACT_FILES:
            raise ValueError("qualification archive has an unexpected file inventory")
        if sum(item.file_size for item in entries) > MAX_ARTIFACT:
            raise ValueError("qualification archive exceeds its uncompressed bound")
        for item in entries:
            extract_file(package, item, staged)


def extract_file(package, item, staged):
    if item.is_dir() or stat.S_IFMT(item.external_attr >> 16) not in (0, stat.S_IFREG):
        raise ValueError("qualification archive requires regular files")
    path = staged / item.filename
    path.parent.mkdir(parents=True, exist_ok=True)
    with package.open(item) as source, path.open("xb") as output:
        shutil.copyfileobj(source, output)


def verify_qualified_tools(tools, source, run):
    for name in TOOLS[:2]:
        (tools / name).chmod(0o755)
    subprocess.run([sys.executable, "-B", "-m", "fixtures.release_tool", "verify", tools, source, str(run), "source"],
                   env={"PYTHONPATH": str(ROOT / "scripts")}, check=True)


def verify_native_candidate(staged, expected, packages):
    name = draft_intake.ARCHIVES["linux/amd64"]
    binary = staged / "mesh"
    with tarfile.open(staged / "dist" / name, "r:gz") as archive:
        with archive.extractfile("mesh") as source, binary.open("xb") as output:
            shutil.copyfileobj(source, output)
    binary.chmod(0o755)
    build = json.loads(subprocess.check_output([binary, "version", "--json"], env={}, timeout=30))
    if (build["version"], build["commit"], build["digest"], build["modified"]) != (
            expected["version"], expected["source"], packages["binaries"][name], False) or build["platform"] != {"os": "linux", "arch": "amd64"}:
        raise ValueError("native candidate differs from its exact version, source or executable hash")


def audit_contents(staged, expected, maker):
    saved = json.loads((staged / "preparation.json").read_bytes())
    if saved["producer"] != maker or saved["binding"] != expected:
        raise ValueError("qualification inputs differ from their producer or proposed release")
    previous_tag, previous_source = expected["previousTag"], expected["previousSource"]
    if published_pin(latest(), previous_tag, previous_source) != saved["predecessor"]:
        raise ValueError("published predecessor metadata changed after preparation")
    packages = package_inventory(staged / "dist", expected)
    if packages != saved["packages"]:
        raise ValueError("qualified package archive or executable bytes changed")
    tools = staged / TOOL_PATH
    if file_hashes(tools, TOOLS) != saved["tools"]:
        raise ValueError("qualified SOURCE tool bytes changed")
    record = json.loads((tools / "release-tool.json").read_bytes())
    if set(record["companions"]) != {"mesh-release-routes"}:
        raise ValueError("qualification requires the pinned SOURCE route tool")
    verify_native_candidate(staged, expected, packages)
    verify_qualified_tools(tools, expected["source"], maker["run"])
    return {"binding": expected, "producer": maker, "packages": packages, "tools": saved["tools"]}


def audit(args, expected):
    if git(ROOT, "rev-parse", "HEAD") != args.source:
        raise ValueError("qualification audit requires the exact checked-out producer source")
    if min(args.run, args.attempt, args.artifact_id) <= 0 or not re.fullmatch(r"sha256:[a-f0-9]{64}", args.artifact_digest):
        raise ValueError("qualification audit requires an exact artifact ID, digest, run and attempt")
    pin = artifact_pin(args)
    maker = {"run": args.run, "attempt": args.attempt, "source": args.source}
    with tempfile.TemporaryDirectory(prefix="release-audit-", dir=args.directory) as directory:
        work = Path(directory)
        archive = work / "artifact.zip"
        installed_artifacts.fetch_archive(installed_storage.archive_url(REPOSITORY, pin["id"]), archive, pin)
        staged = work / "staged"
        extract_qualification(archive, staged)
        return audit_contents(staged, expected, maker)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="operation", required=True)
    for operation in ("prepare", "compare", "qualify", "audit"):
        command = commands.add_parser(operation)
        command.add_argument("directory", type=lambda value: Path(value).absolute())
        command.add_argument("source")
        command.add_argument("version")
        if operation == "qualify":
            continue
        command.add_argument("previous_tag")
        command.add_argument("previous_source")
    for operation in ("prepare", "qualify"):
        commands.choices[operation].add_argument("--goreleaser", default="goreleaser")
    commands.choices["prepare"].add_argument("--cache", type=lambda value: Path(value).absolute())
    commands.choices["prepare"].add_argument("--skip-history", action="store_true",
                                             help="run only the local package and tool control")
    commands.choices["compare"].add_argument("--writer-dist", type=Path,
                                             help="compare with an independent local build")
    accept = commands.choices["audit"]
    for field in ("run", "attempt", "artifact-id"):
        accept.add_argument("--" + field, type=int, required=True)
    accept.add_argument("--artifact-digest", required=True)
    args = parser.parse_args()
    if args.operation == "qualify":
        result = qualify(args)
    else:
        execute = {"prepare": prepare, "compare": compare, "audit": audit}[args.operation]
        result = execute(args, binding(args))
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
