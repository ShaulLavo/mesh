"""Failure evidence the signed successor proof reports."""
import importlib.util
import tempfile
import unittest
from pathlib import Path

SOURCE = Path(__file__).with_name("prove-signed-successor.py")
SPEC = importlib.util.spec_from_file_location("prove_signed_successor", SOURCE)
PROOF = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(PROOF)


class FixtureLogsTest(unittest.TestCase):
    def test_reports_client_daemon_and_worker_logs(self):
        with tempfile.TemporaryDirectory() as path:
            root = Path(path)
            (root / "client.err").write_text("client failed to attach\n")
            (root / "daemon.err").write_bytes(b"x" * 20000 + b"daemon tail\n")
            (root / "daemon.log").write_text("")
            worker = root / "state" / "s" / "QQ68"
            worker.mkdir(parents=True)
            (worker / "worker.log").write_text("worker started\n")
            notes = PROOF.fixture_logs(root)
        self.assertEqual([note.splitlines()[0] for note in notes],
                         ["--- client.err", "--- daemon.err", "--- daemon.log", "--- state/s/QQ68/worker.log"])
        self.assertIn("client failed to attach", notes[0])
        self.assertTrue(notes[1].endswith("daemon tail\n") and len(notes[1]) < 16100)
        self.assertIn("(empty)", notes[2])
        self.assertIn("worker started", notes[3])


if __name__ == "__main__":
    unittest.main()
