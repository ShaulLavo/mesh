#!/usr/bin/env python3
"""Exercise the app-server reader of the native recovery probe."""
import os
from pathlib import Path
import runpy
import threading
import unittest

PROBE = runpy.run_path(str(Path(__file__).resolve().parent / "probe-agent-recovery-native.py"))


class RepliesTests(unittest.TestCase):
    def setUp(self):
        reader, self.writer = os.pipe()
        self.stream = os.fdopen(reader, "rb")
        self.addCleanup(self.stream.close)
        self.replies = PROBE["Replies"](self.stream)

    def test_finds_every_line_of_one_write(self):
        self.addCleanup(os.close, self.writer)
        os.write(self.writer, b'{"method":"notice"}\n{"id":1}\n{"id":2,"result":{}}\n')
        self.assertEqual(self.replies.wait_for(1, seconds=5), {"id": 1})
        self.assertEqual(self.replies.wait_for(2, seconds=5), {"id": 2, "result": {}})

    def test_joins_a_line_written_in_parts(self):
        self.addCleanup(os.close, self.writer)
        os.write(self.writer, b'{"id"')
        rest = threading.Timer(0.05, os.write, (self.writer, b':1}\n'))
        rest.start()
        self.addCleanup(rest.join)
        self.assertEqual(self.replies.wait_for(1, seconds=5), {"id": 1})

    def test_reports_silence_and_a_closed_server(self):
        with self.assertRaisesRegex(ValueError, "timed out"):
            self.replies.wait_for(1, seconds=0)
        os.close(self.writer)
        with self.assertRaisesRegex(ValueError, "closed"):
            self.replies.wait_for(1, seconds=5)


if __name__ == "__main__":
    unittest.main()
