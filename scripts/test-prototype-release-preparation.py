import argparse
import importlib.util
import json
import os
import re
import tempfile
import unittest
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
MAIN = {"GITHUB_REPOSITORY": "ShaulLavo/mesh", "GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/main",
        "GITHUB_WORKFLOW_REF": PREP.CI_WORKFLOW,
        "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_SHA": SOURCE, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "2"}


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


class WorkflowPreparationTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="mesh-workflow-preparation-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.stage = self.root / "artifact"
        self.stage.mkdir()
        self.args = argparse.Namespace(directory=self.stage, source=SOURCE, destination=self.root / "output")
        self.latest = {
            "id": 7, "tag_name": EXPECTED["previousTag"], "target_commitish": PREVIOUS, "draft": False, "prerelease": False,
            "assets": [{"name": name, "id": index + 8, "size": 31, "state": "uploaded", "digest": "sha256:" + "c" * 64}
                       for index, name in enumerate(PREP.release_documents.PHYSICAL)]}
        self.pin = PREP.published_pin(self.latest, EXPECTED["previousTag"], PREVIOUS)
        self.packages = {"files": {"mesh_linux_amd64.tar.gz": "archive"}, "binaries": {"mesh_linux_amd64.tar.gz": "binary"}}
        environment = patch.dict(os.environ, MAIN)
        environment.start()
        self.addCleanup(environment.stop)

    def package_artifact(self, **changes):
        (self.stage / "dist").mkdir(exist_ok=True)
        (self.stage / "dist/checksums.txt").write_text("verified bytes\n")
        receipt = {"binding": EXPECTED, "producer": PRODUCER, "predecessor": self.pin, "packages": self.packages}
        (self.stage / "preparation.json").write_text(json.dumps(receipt | changes))

    def use_packages(self, expected=EXPECTED, files=None):
        files = self.packages if files is None else files
        with patch.object(PREP, "latest", return_value=self.latest), patch.object(PREP, "package_inventory", return_value=files):
            PREP.reuse_packages(self.args, expected)

    def test_missing_preparation_does_not_stage_any_bytes(self):
        with self.assertRaises(FileNotFoundError):
            self.use_packages()
        self.assertFalse(self.args.destination.exists())

    def test_exact_packages_are_staged_after_validation(self):
        self.package_artifact()
        self.use_packages()
        self.assertEqual((self.args.destination / "checksums.txt").read_text(), "verified bytes\n")

    def test_stale_reservation_and_producer_do_not_stage_packages(self):
        self.package_artifact()
        for field, value in (("version", "v0.1.348"), ("previousTag", "v0.1.345"), ("previousSource", SOURCE)):
            with self.assertRaisesRegex(ValueError, "another producer or reservation"):
                self.use_packages(EXPECTED | {field: value})
        self.package_artifact(producer=PRODUCER | {"attempt": 1})
        with self.assertRaisesRegex(ValueError, "another producer or reservation"):
            self.use_packages()
        self.assertFalse(self.args.destination.exists())

    def test_live_metadata_or_package_byte_change_blocks_reuse(self):
        self.package_artifact()
        first = self.latest["assets"][0]
        first["id"] += 1
        with self.assertRaisesRegex(ValueError, "predecessor metadata changed"):
            self.use_packages()
        first["id"] -= 1
        with self.assertRaisesRegex(ValueError, "archive or executable bytes changed"):
            self.use_packages(files=self.packages | {"binaries": {}})
        self.assertFalse(self.args.destination.exists())

    def test_exact_tools_can_be_reused_without_a_matching_version_or_predecessor(self):
        for name in PREP.TOOLS[:2]:
            (self.stage / name).write_bytes(name.encode())
        (self.stage / "release-tool.json").write_text(json.dumps({"companions": {"mesh-release-routes": {}}}))
        (self.stage / "producer.json").write_text(json.dumps(PRODUCER))
        with patch.object(release_tool, "verify") as verify:
            PREP.reuse_tools(self.args)
        verify.assert_called_once_with(self.stage, SOURCE, 42, "source")
        self.assertEqual({path.name for path in self.args.destination.iterdir()}, set(PREP.TOOLS))

    def test_pr_fork_and_other_run_cannot_enter_reuse(self):
        for key, value in (("GITHUB_EVENT_NAME", "pull_request"), ("GITHUB_REF", "refs/pull/515/merge"),
                           ("GITHUB_REPOSITORY", "fork/mesh"), ("GITHUB_SHA", PREVIOUS),
                           ("GITHUB_WORKFLOW_REF", PREP.CI_WORKFLOW.replace("ci.yml", "release.yml"))):
            with patch.dict(os.environ, {key: value}), self.assertRaisesRegex(ValueError, "hosted Mesh main push"):
                PREP.producer(SOURCE)
        self.package_artifact(producer=PRODUCER | {"run": 41})
        with self.assertRaisesRegex(ValueError, "another producer or reservation"):
            self.use_packages()

    def test_workflow_fallbacks_and_required_stages(self):
        workflows = PREP.ROOT / ".github/workflows"
        ci = (workflows / "ci.yml").read_text()
        release = (workflows / "release.yml").read_text()
        proofs = (workflows / "update-proofs.yml").read_text()
        jobs = re.findall(r"^  ([\w-]+):\n(?=    (?:name|if|runs-on):)", ci, re.MULTILINE)
        self.assertIn("packaging", jobs)
        self.assertNotRegex(ci, r"(?m)^  (prepare-release|release-preparation):")
        self.assertIn("if: steps.prepare-release.outcome != 'success'", ci)
        self.assertIn("needs: gate", ci.split("\n  publish:\n")[-1])
        self.assertIn("group: mesh-stable-publication", release)
        build = release.split("\n  build:\n")[1].split("\n  reconcile-cask:\n")[0]
        self.assertIn("needs: reserve", build)
        self.assertIn("if: steps.reuse-prepared-packages.outcome != 'success'", build)
        self.assertLess(build.index("Verify final archives"), build.index("gh release upload"))
        self.assertLess(build.index("gh release upload"), build.index("prepare-draft-intake.py capture"))
        self.assertIn("if: steps.reuse-prepared-tools.outcome != 'success'", proofs)
        self.assertIn("scripts/acquire-release-history.py", proofs)
        self.assertIn("needs: [reserve, publish, verify-readers, publication-native]", release)


if __name__ == "__main__":
    unittest.main()
