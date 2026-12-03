import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash, generateKeyPairSync, sign, type KeyObject } from "node:crypto";
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { DatabaseSync } from "node:sqlite";

const tools = "e18ba83d8432fff9aa5355cccca7ae624bc441ab";
const source = "7".repeat(40);
const version = "v0.1.459";
const repository = "repos/ShaulLavo/mesh";
const releaseURL = `${repository}/releases/101`;
const release = {
  id: 101,
  draft: true,
  tag_name: version,
  target_commitish: source,
  repository: "ShaulLavo/mesh",
  intake_run: 42,
  frozen_baselines: [],
  url: `https://api.github.com/${releaseURL}`,
  html_url: `https://github.com/ShaulLavo/mesh/releases/tag/${version}`,
};
const archives = ["mesh_darwin_arm64.tar.gz", "mesh_linux_amd64.tar.gz", "mesh_linux_arm64.tar.gz"];
const sideAssets = ["mesh-update-v2.json", "mesh-update-v2.sig", "mesh-darwin-arm64", "mesh-linux-amd64", "mesh-linux-arm64"];

function command(file: string, args: readonly string[], options: { cwd?: string; env?: NodeJS.ProcessEnv } = {}) {
  const result = spawnSync(file, args, { encoding: "buffer", timeout: 30_000, ...options });
  assert.ifError(result.error);
  return result;
}

function run(file: string, args: readonly string[], options?: Parameters<typeof command>[2]) {
  const result = command(file, args, options);
  assert.equal(result.status, 0, result.stderr.toString());
  return result.stdout;
}

function rejects(message: RegExp, file: string, args: readonly string[], options?: Parameters<typeof command>[2]) {
  const result = command(file, args, options);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr.toString(), message);
}

function sha(path: string) {
  return createHash("sha256").update(readFileSync(path)).digest("hex");
}

function asset(directory: string, name: string, id: number) {
  const path = join(directory, name);
  return { id, name, state: "uploaded", digest: `sha256:${sha(path)}`, size: readFileSync(path).length };
}

function createArchives(directory: string, image: string, content: string) {
  mkdirSync(directory);
  for (const name of archives) {
    writeFileSync(join(image, "mesh"), `${content} ${name}\n`);
    run("tar", ["-czf", join(directory, name), "-C", image, "mesh"]);
  }
}

function prepareSigned(verifier: string, directory: string, output: string, privateKey: KeyObject) {
  run(verifier, ["prepare", version, directory, output]);
  const signature = sign(null, readFileSync(join(output, "mesh-update-v2.json")), privateKey);
  writeFileSync(join(output, "mesh-update-v2.sig"), signature);
}

function mockGh(root: string, args: readonly string[]) {
  const [method, url] = args;
  assert.equal(method, "api");
  if (url === releaseURL) {
    process.stdout.write(JSON.stringify(release));
    return;
  }
  if (url === `${releaseURL}/assets?per_page=100&page=1`) {
    process.stdout.write(readFileSync(join(root, "live.json")));
    return;
  }
  const id = /^repos\/ShaulLavo\/mesh\/releases\/assets\/(\d+)$/.exec(url)?.[1];
  assert.ok(id);
  assert.deepEqual(args.slice(2), ["-H", "Accept: application/octet-stream"]);
  process.stdout.write(readFileSync(join(root, id)));
}

function shellQuote(value: string) {
  return "'" + value.replaceAll("'", "'\\''") + "'";
}

function mockEnvironment(root: string, publicKey: string, receipt: string): NodeJS.ProcessEnv {
  const bin = join(root, "bin");
  mkdirSync(bin);
  const launch = [process.execPath, import.meta.filename, "--mock-gh", root].map(shellQuote).join(" ");
  writeFileSync(join(bin, "gh"), `#!/bin/sh\nexec ${launch} "$@"\n`, { mode: 0o700 });
  return {
    PATH: `${bin}:${process.env.PATH}`,
    PYTHONPATH: "scripts",
    PYTHONDONTWRITEBYTECODE: "1",
    MESH_BRIDGE_SOURCE: source,
    MESH_LEGACY_TOOL_SHA: tools,
    GITHUB_RUN_ID: "42",
    MESH_UPDATE_PUBLIC_KEY: publicKey,
    MESH_BRIDGE_SIDE_ASSETS: receipt,
  };
}

function checkIntake(root: string, legacy: string, verifier: string) {
  const image = join(root, "image");
  const draft = join(root, "draft");
  const alternate = join(root, "alternate");
  mkdirSync(image);
  createArchives(draft, image, "tested");
  createArchives(alternate, image, "different");
  writeFileSync(join(draft, "checksums.txt"), archives.map((name) => `${sha(join(draft, name))}  ${name}\n`).join(""));
  const legacyNames = ["mesh-documents.tar.gz", "mesh-update.sig.json", "mesh-release.json", "mesh-update-root.json", "mesh.rb"];
  for (const name of legacyNames) writeFileSync(join(draft, name), name);
  const legacyAssets = archives.concat(["checksums.txt"], legacyNames).map((name, index) => asset(draft, name, index + 1));
  writeFileSync(join(draft, "draft.json"), JSON.stringify({ ...release, assets: legacyAssets }));
  const keypair = generateKeyPairSync("ed25519");
  const publicKey = keypair.publicKey.export({ format: "der", type: "spki" }).subarray(-32).toString("base64");
  const signed = join(root, "signed");
  const wrong = join(root, "wrong");
  prepareSigned(verifier, draft, signed, keypair.privateKey);
  prepareSigned(verifier, alternate, wrong, keypair.privateKey);

  function makeLive(directory: string) {
    const pins = sideAssets.map((name, index) => asset(directory, name, index + 20));
    for (const pin of pins) copyFileSync(join(directory, pin.name), join(root, String(pin.id)));
    return legacyAssets.concat(pins);
  }

  const receipt = join(root, "receipt.json");
  const options = { cwd: legacy, env: mockEnvironment(root, publicKey, receipt) };
  const seal = ["scripts/prepare-draft-intake.py", "seal-bridge", draft, version, source,
    "--run", "42", "--verifier", verifier, "--destination", receipt];
  const compare = ["-c", "from fixtures.draft_intake import compare_live; from pathlib import Path; import sys; compare_live(Path(sys.argv[1]), sys.argv[2], sys.argv[3], 42)", draft, version, source];

  const signedInventory = makeLive(signed);
  const live = join(root, "live.json");
  writeFileSync(live, JSON.stringify(signedInventory));
  run("python3", seal, options);
  run("python3", compare, options);
  const observed: unknown = JSON.parse(readFileSync(receipt, "utf8"));
  const pins = signedInventory.filter((item) => item.id >= 20).toSorted((a, b) => a.name.localeCompare(b.name));
  assert.deepEqual(observed, { release: 101, source, tag: version, run: 42, assets: pins });

  const replacedID = signedInventory.map((item) => item.id === 22 ? { ...item, id: 99 } : item);
  writeFileSync(live, JSON.stringify(replacedID));
  rejects(/assets changed after verification/, "python3", compare, options);

  const extra = signedInventory.concat([{ ...signedInventory[0], id: 99, name: "unexpected.bin" }]);
  writeFileSync(live, JSON.stringify(extra));
  rejects(/add only the five signed update assets/, "python3", compare, options);

  rmSync(receipt);
  writeFileSync(live, JSON.stringify(makeLive(wrong)));
  rejects(/differs from its tested archive/, "python3", seal, options);
  writeFileSync(live, JSON.stringify(makeLive(signed)));
  writeFileSync(join(root, "21"), Buffer.alloc(64));
  rejects(/differs from its immutable ID/, "python3", seal, options);

  const badSignature = join(signed, sideAssets[1]);
  writeFileSync(badSignature, Buffer.alloc(64));
  writeFileSync(live, JSON.stringify(makeLive(signed)));
  rejects(/invalid Mesh update signature/, "python3", seal, options);
}

function checkEvidence(root: string, legacy: string) {
  const probe = join(root, "probe");
  const report = join(root, "native.json");
  writeFileSync(probe, `#!/bin/sh
test "$*" = "version --json" || exit 88
digest=$(python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1], "rb").read()).hexdigest())' "$0")
printf '{"version":"${version}","commit":"${source}","digest":"%s","modified":false,"platform":{"os":"linux","arch":"amd64"}}\\n' "$digest"
`, { mode: 0o700 });
  const options = { cwd: legacy, env: { ...process.env, PYTHONDONTWRITEBYTECODE: "1", MESH_BRIDGE_SOURCE: source, MESH_LEGACY_TOOL_SHA: tools, GITHUB_RUN_ID: "42" } };
  run("python3", ["scripts/test-update-reader-publication.py"], options);
  const command = ["scripts/probe-update-reader.py", probe, version, "linux/amd64", report];
  run("python3", command, options);
  const result: unknown = JSON.parse(readFileSync(report, "utf8"));
  assert.deepEqual(result, { schema: 1, epoch: 1, terminalLegacyHop: true,
    build: { version, commit: source, digest: sha(probe), modified: false, platform: { os: "linux", arch: "amd64" } } });
  rejects(/reserved bridge source/, "python3", command, { ...options, env: { ...options.env, MESH_BRIDGE_SOURCE: tools } });

  run("python3", ["-c", `
import os
import sys
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch
sys.path.insert(0, "scripts")
from fixtures import installed_publication
from fixtures.installed_publication import bridge_gates_clear
from fixtures.release_tool import validate_source_run
from fixtures.release_worker_completion import final_label, validate_bridge_settlement
source, tool, root = os.environ["MESH_BRIDGE_SOURCE"], os.environ["MESH_LEGACY_TOOL_SHA"], Path(sys.argv[1])
run = {"head_sha": source, "head_branch": "main", "event": "workflow_dispatch", "path": ".github/workflows/release.yml"}
validate_source_run(run, tool, 42, 24)
validate_source_run(run | {"path": ".github/workflows/release.yml@main"}, tool, 42, 24)
for wrong in (run | {"head_sha": tool}, run | {"path": ".github/workflows/release.yml@other"}, run | {"path": ".github/workflows/ci.yml"}):
    try:
        validate_source_run(wrong, tool, 42, 24)
    except ValueError:
        pass
    else:
        raise AssertionError("wrong workflow accepted")
gates = root / "update" / "helper"
gates.mkdir(parents=True)
for gate in (gates.parent / "activation.gate", gates / "activation-pending"):
    gate.symlink_to(root / "missing")
    assert not bridge_gates_clear(root)
    gate.unlink()
assert bridge_gates_clear(root)
helper = {"sha256": "old", "pid": 100, "device": 1, "inode": 2}
restarted = helper | {"pid": 101}
build = {"digest": "bridge", "stateVersion": 19, "workerProtocol": 1}
evidence = {"helper": restarted, "build": build, "journal": {"verified": {"build": build}},
            "legacyBridge": {"activationGateCleared": True, "helperActivationCleared": True, "helperRetired": True}}
steps = Mock()
steps.observe_workers.return_value = ["old"]
case = SimpleNamespace(
    state=root, releases=SimpleNamespace(verification={"version": "bridge", "source": source}),
    mapped_helper=Mock(return_value=restarted), control=Mock(return_value={"host": {"build": build}}),
    inspect_retained=Mock(), expected_workers=1, route_observer=SimpleNamespace(snapshot=Mock(return_value={})),
    cohort=SimpleNamespace(verify=steps.observe_workers),
)
record = {"hops": [], "priorHelper": helper, "authenticatedTarget": {"version": "bridge", "binary": "bridge", "metadata": "pin"}}
ledger = {"entries": [{"version": "bridge", "metadata": "pin", "workersPreserved": 1}]}
with patch.multiple(installed_publication, verify_observed_route=Mock(), register_running_build=Mock(), retire_bridge_helper=steps.retire_helper):
    installed_publication.validate_published_route(case, record, evidence["journal"], ledger, "bridge", None, False, set())
assert [call[0] for call in steps.mock_calls] == ["retire_helper", "observe_workers"]
steps.retire_helper.assert_called_once_with(case, restarted)
steps.observe_workers.assert_called_once_with(final_label(record))
validate_bridge_settlement(record["final"], helper, {"digest": "old"})
try:
    validate_bridge_settlement(evidence | {"helper": restarted | {"inode": 3}}, helper, {"digest": "old"})
except ValueError:
    pass
else:
    raise AssertionError("replaced helper accepted")
`, root], options);
}

function checkManagementReservationTransfer(root: string) {
  const edgeBackup = join(root, "registry-edge.db");
  const original = join(root, "registry-pc.db");
  const copied = join(root, "registry-copy.db");
  const conflict = join(root, "registry-edge-conflict.db");
  const failed = join(root, "registry-failed.db");
  const edge = Buffer.alloc(32, 1).toString("base64url");
  const pc = Buffer.alloc(32, 2).toString("base64url");
  const other = Buffer.alloc(32, 3).toString("base64url");
  const schema = `
    CREATE TABLE goose_db_version (version_id INTEGER, is_applied INTEGER);
    CREATE TABLE app_names (hostname TEXT PRIMARY KEY, owner_id TEXT NOT NULL, active INTEGER NOT NULL);
    CREATE TABLE private_app_state (key TEXT PRIMARY KEY, data BLOB NOT NULL);
  `;
  const frozenEdge = new DatabaseSync(edgeBackup);
  frozenEdge.exec(schema + `
    INSERT INTO goose_db_version VALUES (13, 1);
    INSERT INTO private_app_state VALUES ('apps.edge', x'01'), ('browser-auth-v1', x'02');
  `);
  frozenEdge.prepare("INSERT INTO app_names VALUES (?, ?, 1), (?, ?, 1)")
    .run("apps.shaulavo.dev", edge, "apps.sprockt.dev", edge);
  const insert = frozenEdge.prepare("INSERT INTO app_names VALUES (?, ?, 0)");
  for (let index = 0; index < 114; index++) {
    insert.run(`expired-${index}.sprockt.dev`, edge);
  }
  frozenEdge.close();
  const legacyPC = new DatabaseSync(original);
  legacyPC.exec(schema + `
    INSERT INTO goose_db_version VALUES (17, 1);
    INSERT INTO private_app_state VALUES ('apps.origin', x'03');
  `);
  legacyPC.close();
  copyFileSync(original, copied);
  copyFileSync(original, failed);
  copyFileSync(edgeBackup, conflict);

  function registry(file: string) {
    const snapshot = new DatabaseSync(file, { readOnly: true });
    try {
      return {
        claims: snapshot.prepare("SELECT hostname, owner_id, active FROM app_names ORDER BY hostname").all()
          .map((claim) => [claim.hostname, claim.owner_id, claim.active]),
        blobs: snapshot.prepare("SELECT key, hex(data) AS data FROM private_app_state ORDER BY key").all()
          .map((blob) => [blob.key, blob.data]),
      };
    } finally {
      snapshot.close();
    }
  }

  const script = join(import.meta.dirname, "../../transfer-n8-management-reservations.mts");
  const before = registry(edgeBackup);
  const beforePC = registry(original);
  const args = [script, copied, edgeBackup, edge, pc];
  assert.deepEqual(JSON.parse(run(process.execPath, args).toString()), { reservations: 116, transferred: 2 });
  const after = registry(copied);
  assert.deepEqual(after.claims, before.claims.map(([hostname, owner, active]) => [
    hostname,
    hostname === "apps.shaulavo.dev" || hostname === "apps.sprockt.dev" ? pc : owner,
    active,
  ]));
  assert.deepEqual(after.blobs, [["apps.edge", "01"], ["apps.origin", "03"], ["browser-auth-v1", "02"]]);
  assert.deepEqual(registry(original), beforePC);
  assert.deepEqual(registry(edgeBackup), before);
  rejects(/no existing app hostname reservations/, process.execPath, args);
  assert.deepEqual(registry(copied), after);

  const changed = new DatabaseSync(conflict);
  changed.prepare("UPDATE app_names SET owner_id = ? WHERE hostname = 'apps.sprockt.dev'").run(other);
  changed.close();
  const beforeConflict = registry(conflict);
  rejects(/expected old edge/, process.execPath, [script, failed, conflict, edge, pc]);
  assert.deepEqual(registry(conflict), beforeConflict);
  assert.deepEqual(registry(failed), beforePC);
}

function checkSettledReceiptAdvancement(root: string) {
  const owner = Buffer.alloc(32, 4).toString("base64url");
  const source = join(root, "receipt-pc-before.db");
  const edge = join(root, "receipt-edge-before.db");
  const current = join(root, "receipt-pc-after.db");
  const currentEdge = join(root, "receipt-edge-after.db");
  const schema = "CREATE TABLE private_app_state (key TEXT PRIMARY KEY, data BLOB NOT NULL)";
  const beforePC = new DatabaseSync(source);
  beforePC.exec(schema);
  beforePC.prepare("INSERT INTO private_app_state VALUES ('apps.origin', ?)").run(JSON.stringify({ apps: {}, sequence: 14 }));
  beforePC.close();
  const beforeEdge = new DatabaseSync(edge);
  beforeEdge.exec(schema + "; CREATE TABLE app_names (hostname TEXT PRIMARY KEY, owner_id TEXT, active INTEGER)");
  beforeEdge.prepare("INSERT INTO app_names VALUES ('apps.sprockt.dev', ?, 1)").run(owner);
  beforeEdge.prepare("INSERT INTO private_app_state VALUES ('apps.edge', ?), ('browser-auth-v1', x'0123')")
    .run(JSON.stringify({ apps: { old: { status: "expired" } }, owners: { [owner]: { sequence: 14, id: "old", result: {} } } }));
  beforeEdge.close();
  copyFileSync(source, current);
  copyFileSync(edge, currentEdge);
  const pc = new DatabaseSync(current);
  const latestEdge = new DatabaseSync(currentEdge);
  pc.exec("UPDATE private_app_state SET data = json_set(data, '$.sequence', 20) WHERE key = 'apps.origin'");
  latestEdge.prepare("UPDATE private_app_state SET data = json_set(data, ?, 20, ?, 'new') WHERE key = 'apps.edge'")
    .run(`$.owners.${owner}.sequence`, `$.owners.${owner}.id`);

  const script = join(import.meta.dirname, "../../check-n8-cutover-receipts.mts");
  const args = [script, source, edge, current, currentEdge, owner];
  assert.deepEqual(JSON.parse(run(process.execPath, args).toString()), { previousSequence: 14, sequence: 20 });
  pc.exec("UPDATE private_app_state SET data = json_set(data, '$.sequence', 21) WHERE key = 'apps.origin'");
  rejects(/same settled receipt sequence/, process.execPath, args);
  pc.exec("UPDATE private_app_state SET data = json_set(data, '$.sequence', 20, '$.pending', json('{}')) WHERE key = 'apps.origin'");
  rejects(/pending envelope/, process.execPath, args);
  pc.exec("UPDATE private_app_state SET data = json_remove(data, '$.pending') WHERE key = 'apps.origin'");
  latestEdge.exec("UPDATE private_app_state SET data = json_set(data, '$.apps.old.status', 'active') WHERE key = 'apps.edge'");
  rejects(/changed since rehearsal/, process.execPath, args);
  latestEdge.close();
  pc.close();
}

function checkRollbackRoute(root: string, legacy: string) {
  // ARM64 artifact 15676474708, groups/published-chain-rb/0/published-chain-rb-managed-native-pair.json.
  const fixture = join(import.meta.dirname, "arm64-rollback-route.json");
  run("python3", ["-c", `
import json
import sys
from pathlib import Path
from unittest import TestCase
from unittest.mock import patch

sys.path.insert(0, "scripts")
from fixtures import release_publication_platform as platform
from fixtures import release_worker_completion as completion

root, fixture = map(Path, sys.argv[1:])
data = json.loads(fixture.read_bytes())
result = data["result"]
recorded = result["publication"]
publication = {key: recorded[key] for key in ("release", "candidate", "harness")}
selection = {"workers": [
    {"version": build["version"], "protocol": build["workerProtocol"],
     "artifact": {"platform": build["platform"], "binarySha256": build["digest"]}}
    for build in (result["updates"][0]["sourceBuild"], result["updates"][0]["final"]["build"])
]}
group = {"index": 0, "members": [None] * (data["workerCount"] - 1)}
scenario = dict(scenario=recorded["scenario"], via=result["via"], rollback=result["rollback"])
task = dict(scenario, group=group)
inventory = dict(platform="linux/arm64", routeContract=result["routeContract"])
directory = root / "groups" / task["scenario"] / str(group["index"])
directory.mkdir(parents=True)
observations = directory / "cohort.json"
observations.write_text("{}")
receipt = directory / "published-chain-rb-managed-native-pair.json"

def validate():
    receipt.write_text(json.dumps(result))
    route = {**scenario, "routeContract": inventory["routeContract"], "groups": [{
        "group": group, "result": completion.asset(root, receipt), "observations": completion.asset(root, observations),
    }]}
    with patch.object(completion.groups, "validate_observations", return_value={"stateRun": "fixture"}):
        return platform.validate_task(root, inventory, task, {"id": "fixture", "route": route}, publication, selection)

assert validate() == (str(receipt.relative_to(root)), "fixture")
result["updates"][-1]["final"]["build"] = result["updates"][0]["final"]["build"]
TestCase().assertRaisesRegex(ValueError, "installed case executes another authenticated image", validate)
`, root, fixture], { cwd: legacy, env: { ...process.env, PYTHONDONTWRITEBYTECODE: "1" } });
}

function checkProofProgress(root: string, legacy: string) {
  run("python3", ["-c", `
import runpy
import subprocess
import sys
from collections import deque
from pathlib import Path
from types import SimpleNamespace
from unittest import TestCase
from unittest.mock import patch

sys.path.insert(0, "scripts")
runner = runpy.run_path("scripts/run-update-proofs.py")
wait = runner["wait_for_transition"]

class Fixture:
    def __init__(self, log, events, finish):
        self.log, self.events, self.finish = log, deque(events), finish
        self.now = 0
        log.write_bytes(b"")
        self.publish()

    def publish(self):
        while self.events and self.events[0][0] <= self.now:
            _, message = self.events.popleft()
            with self.log.open("ab") as stream:
                stream.write(message)

    def poll(self):
        return 0 if self.now >= self.finish else None

    def wait(self, timeout):
        self.now += timeout
        self.publish()
        if self.poll() is None:
            raise subprocess.TimeoutExpired("fixture", timeout)
        return 0

def check(name, events, finish, failure=None):
    log = Path(sys.argv[1]) / (name + ".log")
    fixture = Fixture(log, events, finish)
    clock = SimpleNamespace(monotonic=lambda: fixture.now)
    with patch.dict(wait.__globals__, time=clock):
        if failure:
            TestCase().assertRaisesRegex(RuntimeError, failure, wait, fixture, log)
            return
        assert wait(fixture, log) == 0

progress = b"native proof progress: group 1/1 started\\n"
check("progressing", [(0, b"native proof groups: 3\\nnative proof progress: group 1/3 started\\n"),
    (210, b"rollback boundary startup-17-before-interrupt passed, worker 10, shell 11\\n"),
    (240, b"native proof progress: group 1/3 verified and cleaned\\nnative proof progress: group 2/3 started\\n"),
    (450, b"native proof progress: group 2/3 verified and cleaned\\nnative proof progress: group 3/3 started\\n"),
    (650, b"native proof progress: group 3/3 verified and cleaned\\n")], 700)
check("stalled", [(0, b"native proof groups: 1\\n" + progress),
    (120, b"still printing unrelated output\\n"), (300, b"native proof progress: incomplete")],
    600, "made no progress after .*group 1/1 started")
check("aggregate", [(0, b"native proof groups: 1\\n")] + [(at, progress) for at in range(0, 2400, 120)],
    2400, "exceeded bounded group budget")
`, root], { cwd: legacy, env: { ...process.env, PYTHONDONTWRITEBYTECODE: "1" } });
}

function check(verifier: string) {
  const root = mkdtempSync(join(tmpdir(), "mesh-bridge-"));
  try {
    const archive = join(root, "pinned.tar");
    const legacy = join(root, "legacy");
    mkdirSync(legacy);
    run("git", ["archive", "--output", archive, tools]);
    run("tar", ["-xf", archive, "-C", legacy]);
    run("git", ["apply", join(import.meta.dirname, "legacy-tools.patch")], { cwd: legacy });
    checkIntake(root, legacy, verifier);
    checkEvidence(root, legacy);
    checkManagementReservationTransfer(root);
    checkSettledReceiptAdvancement(root);
    checkRollbackRoute(root, legacy);
    checkProofProgress(root, legacy);
    process.stdout.write("Bridge draft intake and native evidence mocks passed\n");
  } finally {
    rmSync(root, { recursive: true });
  }
}

if (process.argv[2] === "--mock-gh") {
  mockGh(process.argv[3], process.argv.slice(4));
} else {
  assert.equal(process.argv.length, 3, "usage: node check.mts PATH-TO-MESH-UPDATE-ASSETS");
  check(resolve(process.argv[2]));
}
