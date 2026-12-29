"""Integration: the firmware DeviceSimulator against the Go server binary.

The Python server is gone; these tests build the Go server and drive
it over HTTP through the simulator, which replays the drain semantics
of crosspoint-reader's PluginEvents.cpp (template substitution, .part
swap, outbox lines, at-least-once delivery). If the Go server and the
firmware model agree here, the on-device risk left is the firmware
build itself, not the protocol.
"""
from __future__ import annotations

import os
import shutil
import socket
import subprocess
import sys
import time
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from helpers import DeviceSimulator, make_epub  # noqa: E402

ROOT = Path(__file__).resolve().parent.parent
TOKEN = "<redacted>"


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class SimulatorAgainstGoServer(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        go = shutil.which("go")
        if go is None:
            raise unittest.SkipTest("go toolchain not available")
        cls.bin_dir = Path(cls._mkdtemp())
        cls.binary = cls.bin_dir / "sleep-sync-server"
        subprocess.run([go, "build", "-o", str(cls.binary), "."],
                       cwd=ROOT / "server", check=True, capture_output=True, text=True)

    @staticmethod
    def _mkdtemp() -> str:
        import tempfile
        return tempfile.mkdtemp(prefix="sleepsync-sim-", dir="/tmp")

    def setUp(self):
        import tempfile
        self.tmp = Path(tempfile.mkdtemp(prefix="sleepsync-sim-", dir="/tmp"))
        self.data_dir = self.tmp / "data"
        self.port = free_port()
        env = dict(os.environ, SLEEP_SYNC_TOKEN=TOKEN)
        self.proc = subprocess.Popen(
            [str(self.binary), "serve", "--data-dir", str(self.data_dir),
             "--bind", "127.0.0.1", "--port", str(self.port)],
            env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.addCleanup(self.proc.kill)
        self.base = f"http://127.0.0.1:{self.port}"
        for _ in range(100):
            try:
                with socket.create_connection(("127.0.0.1", self.port), timeout=0.2):
                    break
            except OSError:
                time.sleep(0.05)
        else:
            self.fail("Go server did not start")
        self.sd = self.tmp / "sd"
        (self.sd / "Books" / "Sync").mkdir(parents=True)
        self.device = DeviceSimulator(
            self.sd, config={"server": self.base, "token": TOKEN})

    def enqueue(self, name: str, marker: str):
        src = self.tmp / name
        src.write_bytes(make_epub(marker))
        subprocess.run([str(self.binary), "enqueue", "--data-dir", str(self.data_dir), str(src)],
                       check=True, capture_output=True, text=True)

    def dest_bytes(self, event_id: str) -> bytes:
        return (self.sd / "Books" / "Sync" / f"{event_id}.epub").read_bytes()

    def test_empty_queue_costs_one_request_and_clears_the_line(self):
        event_id = self.device.queue_event("sleep.enter")
        report = self.device.drain()
        self.assertEqual(report, {"delivered": 1, "stalled": False, "remaining": 0})
        self.assertEqual(len(self.device.requests), 1)
        self.assertEqual(self.dest_bytes(event_id), b"")  # the 204's zero-length file
        self.assertEqual(self.device.library_listing(), [])

    def test_delivery_then_replay_of_the_same_event_id(self):
        self.enqueue("first.epub", "first")
        self.enqueue("second.epub", "second")
        first = self.device.queue_event("sleep.enter", event_id="evt-0001")
        self.device.drain()
        self.assertEqual(self.dest_bytes(first), make_epub("first"))

        self.device.queue_event("sleep.enter", event_id="evt-0001")  # at-least-once replay
        self.device.drain()
        self.assertEqual(self.dest_bytes(first), make_epub("first"))  # same book again

        second = self.device.queue_event("sleep.enter", event_id="evt-0002")
        self.device.drain()
        self.assertEqual(self.dest_bytes(second), make_epub("second"))
        listed = [p.split("/")[-1] for p in self.device.library_listing()]
        self.assertEqual(sorted(listed), ["evt-0001.epub", "evt-0002.epub"])

    def test_aborted_delivery_keeps_the_book_for_the_next_drain(self):
        self.enqueue("only.epub", "only")
        event_id = self.device.queue_event("sleep.enter", event_id="evt-0009")
        line = self.device.queued_lines()[0]
        self.assertFalse(self.device.deliver_line(line, abort_after=3))  # connection dies mid-body
        self.assertEqual(len(self.device.queued_lines()), 1)             # line stays queued
        report = self.device.drain()
        self.assertEqual(report["delivered"], 1)
        self.assertEqual(self.dest_bytes(event_id), make_epub("only"))


if __name__ == "__main__":
    unittest.main()
