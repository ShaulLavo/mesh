#!/usr/bin/env python3
"""Exercise the app-server reader of the native recovery probe."""
import contextlib
import os
from pathlib import Path
import runpy
import threading
import unittest
from unittest.mock import patch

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

    def test_stops_at_the_deadline_while_other_lines_arrive(self):
        stopped = threading.Event()

        def notify():
            with contextlib.suppress(BrokenPipeError):
                while not stopped.is_set():
                    os.write(self.writer, b'{"method":"notice"}\n' * 100)

        def finish():
            end.cancel()
            stopped.set()
            self.stream.close()  # ends a write that waits for room in the pipe
            notices.join()
            os.close(self.writer)

        notices = threading.Thread(target=notify)
        end = threading.Timer(3, stopped.set)
        self.addCleanup(finish)
        notices.start()
        end.start()
        with self.assertRaisesRegex(ValueError, "timed out"):
            self.replies.wait_for(1, seconds=0.2)
        self.assertFalse(stopped.is_set(), "waited until the notices ended")

    def test_limits_each_line(self):
        self.addCleanup(os.close, self.writer)
        limits = PROBE["Replies"].read.__globals__
        with patch.dict(limits, {"MAX_REPLY_BYTES": 32}):
            os.write(self.writer, b'{"id":1,"result":"123456"}\n{"method":"notice"}\n')
            self.assertEqual(self.replies.wait_for(1, seconds=5)["result"], "123456")
            os.write(self.writer, b'{"id":2,"result":"' + b"x" * 32)
            with self.assertRaisesRegex(ValueError, "exceeded limit"):
                self.replies.wait_for(2, seconds=5)


if __name__ == "__main__":
    unittest.main()
