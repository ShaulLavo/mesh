#!/usr/bin/env python3
import argparse
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from fixtures import release_tool

SPEC = importlib.util.spec_from_file_location("preparation", Path(__file__).with_name("prototype-release-preparation.py"))
PREP = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(PREP)
SOURCE = "a" * 40
PREVIOUS = "b" * 40
EXPECTED = {"source": SOURCE, "version": "v0.1.347", "previousTag": "v0.1.346", "previousSource": PREVIOUS}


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


if __name__ == "__main__":
    unittest.main()
