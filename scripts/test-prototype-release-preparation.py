import argparse
import hashlib
import importlib.util
import json
import os
import re
import subprocess
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest.mock import patch

from fixtures import release_tool

SPEC = importlib.util.spec_from_file_location("preparation", Path(__file__).with_name("prototype-release-preparation.py"))
PREP = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(PREP)
SOURCE = "a" * 40
PREVIOUS = "b" * 40
EXPECTED = {"source": SOURCE, "version": "v0.1.347", "previousTag": "v0.1.346", "previousSource": PREVIOUS}
PRODUCER = {"source": SOURCE, "run": 42, "attempt": 2}


class PreparationTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="mesh-preparation-test-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.tools = self.root / "tools/linux-amd64"
        self.tools.mkdir(parents=True)
        for name in PREP.TOOLS:
            (self.tools / name).write_bytes(name.encode())
        self.history = self.root / "history"
        docs = self.history / "documents" / EXPECTED["previousTag"]
        docs.mkdir(parents=True)
        self.manifest = docs / "mesh-release.json"
        self.manifest.write_text(json.dumps({"schema": 1, "commit": PREVIOUS, "version": EXPECTED["previousTag"]}))
        self.history_index = self.history / "history.json"
        self.history_index.write_text(json.dumps([{"tag": EXPECTED["previousTag"], "assets": [
            {"name": "mesh-release.json", "sha256": release_tool.digest(self.manifest)}]}]))
        self.packages = {"files": {"mesh_linux_amd64.tar.gz": "archive"}, "binaries": {"mesh_linux_amd64.tar.gz": "binary"}}
        result = {"binding": EXPECTED, "packages": self.packages, "tools": PREP.file_hashes(self.tools, PREP.TOOLS),
                  "history": PREP.history_binding(self.history, EXPECTED)}
        (self.root / "preparation.json").write_text(json.dumps(result))
        self.args = argparse.Namespace(directory=self.root, writer_dist=None)

    def compare(self, expected, packages=None):
        files = self.packages if packages is None else packages
        with patch.object(PREP, "package_inventory", return_value=files):
            return PREP.compare(self.args, expected)

    def test_reservation_dimensions_are_independent(self):
        expected_match = {"sourceToolsMatch": True, "candidateIdentityMatches": True, "predecessorMatches": True}
        self.assertEqual(self.compare(EXPECTED), expected_match)
        self.assertEqual(self.compare(EXPECTED | {"source": "c" * 40}),
                         expected_match | {"sourceToolsMatch": False, "candidateIdentityMatches": False})
        for key, value in (("previousTag", "v0.1.345"), ("previousSource", "c" * 40)):
            self.assertEqual(self.compare(EXPECTED | {key: value}), expected_match | {"predecessorMatches": False})
        moved = EXPECTED | {"previousTag": "v0.1.347", "previousSource": "c" * 40, "version": "v0.1.348"}
        self.assertEqual(self.compare(moved), expected_match | {"predecessorMatches": False, "candidateIdentityMatches": False})

    def test_candidate_archive_and_executable_mutations_are_rejected(self):
        for kind in ("files", "binaries"):
            with self.subTest(kind=kind), self.assertRaisesRegex(ValueError, "prepared archive or executable bytes"):
                self.compare(EXPECTED, self.packages | {kind: {"mesh_linux_amd64.tar.gz": "changed"}})

    def test_source_tool_mutation_is_rejected(self):
        (self.tools / "mesh-release-routes").write_bytes(b"changed")
        with self.assertRaisesRegex(ValueError, "prepared bytes"):
            self.compare(EXPECTED)

    def test_history_manifest_and_inventory_mutations_are_rejected(self):
        original = self.manifest.read_bytes()
        self.manifest.write_bytes(original.replace(PREVIOUS.encode(), SOURCE.encode()))
        with self.assertRaisesRegex(ValueError, "authenticated reference"):
            self.compare(EXPECTED)
        self.manifest.write_bytes(original)
        self.history_index.write_text(self.history_index.read_text() + "\n")
        with self.assertRaisesRegex(ValueError, "acquired bytes"):
            self.compare(EXPECTED)

    def test_verified_predecessor_manifest_still_requires_the_expected_commit(self):
        with self.assertRaisesRegex(ValueError, "different source"):
            PREP.history_binding(self.history, EXPECTED | {"previousSource": SOURCE})


class QualificationTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="mesh-release-qualification-test-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.scratch = self.root / "scratch"
        self.scratch.mkdir()
        self.args = argparse.Namespace(directory=self.scratch, source=SOURCE, run=42, attempt=2, artifact_id=7)
        self.latest = {
            "id": 6, "tag_name": EXPECTED["previousTag"], "target_commitish": PREVIOUS, "draft": False, "prerelease": False,
            "assets": [{"name": name, "id": index + 8, "size": 31, "state": "uploaded", "digest": "sha256:" + "c" * 64}
                       for index, name in enumerate(PREP.release_documents.PHYSICAL)]}
        self.pin = PREP.published_pin(self.latest, EXPECTED["previousTag"], PREVIOUS)
        self.packages = {"files": {"mesh_linux_amd64.tar.gz": "archive"}, "binaries": {"mesh_linux_amd64.tar.gz": "binary"}}
        self.archive = self.root / "artifact.zip"
        self.build_archive()
        self.run = {"id": 42, "run_attempt": 2, "head_repository": {"full_name": PREP.REPOSITORY}, "head_sha": SOURCE,
                    "status": "completed", "conclusion": "success", "head_branch": "control", "event": "workflow_dispatch",
                    "path": PREP.WORKFLOW + "@control"}
        self.job = {"run_id": 42, "run_attempt": 2, "head_sha": SOURCE, "name": PREP.QUALIFICATION_JOB,
                    "status": "completed", "conclusion": "success", "started_at": "2026-11-21T20:00:00Z",
                    "completed_at": "2026-11-21T20:02:00Z", "steps": [
                        {"name": PREP.UPLOAD_STEP, "status": "completed", "conclusion": "success",
                         "started_at": "2026-11-21T20:00:59Z", "completed_at": "2026-11-21T20:01:01Z"}]}
        self.start_mock(PREP, "git", return_value=SOURCE)
        self.start_mock(PREP.installed_artifacts, "api", side_effect=self.api)
        self.jobs = self.start_mock(PREP.installed_artifacts, "pages", return_value=[self.job])
        self.transfer = self.start_mock(PREP.installed_storage, "archive_url", return_value=self.archive.as_uri())
        self.start_mock(PREP, "package_inventory", return_value=self.packages)
        self.probe = self.start_mock(PREP, "verify_native_candidate")
        self.verify = self.start_mock(PREP, "verify_qualified_tools")

    def start_mock(self, owner, name, **kwargs):
        mock = patch.object(owner, name, **kwargs)
        self.addCleanup(mock.stop)
        return mock.start()

    def build_archive(self, extra=None, **receipt_changes):
        record = json.dumps({"companions": {"mesh-release-routes": {}}}).encode()
        tools = {name: name.encode() for name in PREP.TOOLS} | {"release-tool.json": record}
        saved = {"binding": EXPECTED, "producer": PRODUCER, "predecessor": self.pin, "packages": self.packages,
                 "tools": {name: hashlib.sha256(raw).hexdigest() for name, raw in tools.items()}}
        files = {name: name.encode() for name in PREP.ARTIFACT_FILES}
        files.update({PREP.TOOL_PATH + "/" + name: raw for name, raw in tools.items()})
        files["preparation.json"] = json.dumps(saved | receipt_changes).encode()
        if extra is not None:
            files[extra] = b"unexpected"
        with zipfile.ZipFile(self.archive, "w") as zipfile_out:
            for name, raw in files.items():
                zipfile_out.writestr(name, raw)
        digest = "sha256:" + release_tool.digest(self.archive)
        self.args.artifact_digest = digest
        self.artifact = {"id": 7, "name": "release-preparation-attempt-2", "size_in_bytes": self.archive.stat().st_size,
                         "digest": digest, "expired": False, "workflow_run": {"id": 42},
                         "created_at": "2026-11-21T20:01:00Z"}

    def api(self, endpoint):
        return {f"{PREP.ACTIONS}/runs/42": self.run, f"{PREP.ACTIONS}/artifacts/7": self.artifact,
                f"repos/{PREP.REPOSITORY}/releases/latest": self.latest}[endpoint]

    def audit(self, expected=EXPECTED):
        try:
            return PREP.audit(self.args, expected)
        finally:
            self.assertFalse(list(self.scratch.iterdir()))

    def test_exact_archive_is_verified_before_tool_execution(self):
        self.assertEqual(self.audit()["packages"], self.packages)
        self.jobs.assert_called_once_with(f"{PREP.ACTIONS}/runs/42/attempts/2/jobs", "jobs")
        self.probe.assert_called_once()
        self.verify.assert_called_once()
        self.assertEqual(self.verify.call_args.args[1:], (SOURCE, 42))

    def test_missing_artifact_never_transfers_or_executes(self):
        with patch.object(PREP.installed_artifacts, "api", side_effect=[self.run, subprocess.CalledProcessError(1, "gh")]):
            with self.assertRaises(subprocess.CalledProcessError):
                self.audit()
        self.transfer.assert_not_called()
        self.verify.assert_not_called()

    def test_wrong_run_attempt_and_job_never_transfer(self):
        self.run["run_attempt"] = 3
        with self.assertRaisesRegex(ValueError, "producer source or attempt"):
            self.audit()
        self.run["run_attempt"] = 2
        for field, value in (("name", "Other job"), ("run_attempt", 1), ("started_at", "2026-11-21T20:01:01Z")):
            self.jobs.return_value = [self.job | {field: value}]
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, "successful producer job"):
                self.audit()
        self.transfer.assert_not_called()
        self.verify.assert_not_called()

    def test_wrong_workflow_branch_never_transfers(self):
        self.run["path"] = PREP.WORKFLOW + "@another-branch"
        with self.assertRaisesRegex(ValueError, "producer source or attempt"):
            self.audit()
        self.transfer.assert_not_called()

    def test_wrong_artifact_name_and_api_digest_never_transfer(self):
        for field, value in (("name", "unrelated"), ("digest", None), ("digest", "sha256:" + "e" * 64)):
            with self.subTest(field=field), patch.dict(self.artifact, {field: value}), self.assertRaisesRegex(ValueError, "pinned live writer archive"):
                self.audit()
        self.transfer.assert_not_called()
        self.verify.assert_not_called()

    def test_archive_outside_upload_step_never_transfers(self):
        self.artifact["created_at"] = "2026-11-21T20:01:10Z"
        with self.assertRaisesRegex(ValueError, "successful upload step"):
            self.audit()
        self.transfer.assert_not_called()
        self.verify.assert_not_called()

    def test_corrupt_archive_and_extra_member_never_execute(self):
        self.archive.write_bytes(b"!" + self.archive.read_bytes()[1:])
        with self.assertRaisesRegex(RuntimeError, "pinned size or SHA-256"):
            self.audit()
        self.build_archive(extra="dist/extra.txt")
        with self.assertRaisesRegex(ValueError, "unexpected file inventory"):
            self.audit()
        self.verify.assert_not_called()

    def test_moved_predecessor_or_changed_pin_never_executes(self):
        self.latest["tag_name"] = "v0.1.347"
        with self.assertRaisesRegex(ValueError, "expected predecessor"):
            self.audit()
        self.latest["tag_name"] = EXPECTED["previousTag"]
        self.latest["assets"][0]["id"] += 1
        with self.assertRaisesRegex(ValueError, "metadata changed"):
            self.audit()
        self.verify.assert_not_called()

    def test_other_producer_in_qualified_receipt_never_executes(self):
        self.build_archive(producer=PRODUCER | {"attempt": 1})
        with self.assertRaisesRegex(ValueError, "producer or proposed release"):
            self.audit()
        self.verify.assert_not_called()

    def test_wrong_effective_native_version_blocks_source_tool_execution(self):
        self.probe.side_effect = ValueError("native candidate differs from its exact version")
        with self.assertRaisesRegex(ValueError, "native candidate differs"):
            self.audit()
        self.verify.assert_not_called()


class PackageContractTests(unittest.TestCase):
    def test_extra_files_fail_before_build_metadata_inspection(self):
        with tempfile.TemporaryDirectory(prefix="mesh-release-contract-test-") as directory:
            dist = Path(directory)
            (dist / "extra.tar.gz").write_bytes(b"extra")
            with self.assertRaisesRegex(ValueError, "unexpected file inventory"):
                PREP.package_inventory(dist, EXPECTED)

    def test_checked_in_cask_contract_rejects_additional_url_or_missing_quarantine(self):
        source = PREP.git(PREP.ROOT, "rev-parse", "HEAD")
        reference = (PREP.ROOT / "Casks/mesh.rb").read_bytes()
        digest = "c" * 64
        candidate = re.sub(rb'(?m)^( +version )"[^"]+"$', rb'\g<1>"0.1.347"', reference)
        candidate = re.sub(rb'(?m)^( +sha256 )"[^"]+"$', rb'\g<1>"' + digest.encode() + b'"', candidate)
        with tempfile.TemporaryDirectory(prefix="mesh-release-cask-test-") as directory:
            path = Path(directory) / "mesh.rb"
            path.write_bytes(candidate)
            PREP.cask_reference(path, EXPECTED | {"source": source}, digest)
            self.reject_changed_cask(path, source, digest, candidate)

    def reject_changed_cask(self, path, source, digest, candidate):
        mutations = (candidate.replace(b"com.apple.quarantine", b"com.apple.bad"),
                     candidate.replace(b'  binary "mesh"', b'  url "https://invalid.invalid"\n  binary "mesh"'),
                     candidate.replace(b'  binary "mesh"', b'  version "0.1.999"\n  binary "mesh"'))
        for raw in mutations:
            path.write_bytes(raw)
            with self.assertRaisesRegex(ValueError, "checked-in Cask"):
                PREP.cask_reference(path, EXPECTED | {"source": source}, digest)


class WorkflowTests(unittest.TestCase):
    def test_producer_is_the_owned_opt_in_workflow_only(self):
        ref = "refs/heads/control"
        context = {"GITHUB_REPOSITORY": PREP.REPOSITORY, "GITHUB_EVENT_NAME": "workflow_dispatch",
                   "GITHUB_WORKFLOW_REF": f"{PREP.REPOSITORY}/{PREP.WORKFLOW}@{ref}", "GITHUB_REF": ref,
                   "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_SHA": SOURCE, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "2"}
        with patch.dict(os.environ, context), patch.object(release_tool, "native_target", return_value={"os": "linux", "arch": "amd64"}):
            self.assertEqual(PREP.producer(SOURCE), PRODUCER)
            self.reject_other_workflows()

    def reject_other_workflows(self):
        for key, value in (("GITHUB_EVENT_NAME", "push"), ("GITHUB_EVENT_NAME", "pull_request"),
                           ("GITHUB_REPOSITORY", "fork/mesh"), ("GITHUB_SHA", PREVIOUS)):
            with patch.dict(os.environ, {key: value}), self.assertRaisesRegex(ValueError, "hosted Mesh opt-in workflow"):
                PREP.producer(SOURCE)

    def test_mandatory_ci_and_writer_do_not_consume_optional_inputs(self):
        workflows = PREP.ROOT / ".github/workflows"
        for name in ("ci.yml", "release.yml", "update-proofs.yml"):
            workflow = (workflows / name).read_text()
            self.assertNotIn("prototype-release-preparation", workflow)
            self.assertNotIn("MESH_PREPARED_HISTORY_CACHE", workflow)
        replay = (workflows / PREP.WORKFLOW.split("/")[-1]).read_text()
        self.assertIn("workflow_dispatch:", replay)
        self.assertIn("actions: read", replay)
        self.assertIn("release-preparation-attempt-${{ github.run_attempt }}", replay)


if __name__ == "__main__":
    unittest.main()
