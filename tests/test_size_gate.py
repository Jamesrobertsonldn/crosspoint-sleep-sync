"""The 1 MB gate: files over the limit are never served, are logged, and stay flagged."""
from __future__ import annotations

import contextlib
import io
import logging
import os
from pathlib import Path
from unittest import mock

from helpers import TempDir, make_epub
import sleep_sync_queue as ssq


class SizeGateTests(TempDir):
    max_bytes = 1000  # keep most tests fast; the real boundary is tested below

    def test_file_at_the_limit_is_served(self):
        self.enqueue("edge.epub", size=1000)
        status, headers, body = self.server.next("1", self.token)
        self.assertEqual((status, len(body)), (200, 1000))
        self.assertEqual(int(headers["content-length"]), 1000)

    def test_oversize_file_is_routed_aside_never_served_and_logged(self):
        big = self.write_source("big.epub", size=1001)
        with self.assertLogs("sleepsync", level="WARNING") as logs:
            status, name, size = self.server.store.enqueue_file(big)
        self.assertEqual((status, name, size), ("oversize", "big.epub", 1001))
        self.assertTrue(any("OVERSIZE" in m and "Calibre Wireless" in m for m in logs.output))
        self.assertEqual(self.queue_names(), [])
        self.assertEqual(self.oversize_names(), ["big.epub"])
        with self.assertLogs("sleepsync", level="INFO"):
            self.assertEqual(self.server.next("1", self.token)[0], 204)  # nothing to serve
        self.assertEqual(self.oversize_names(), ["big.epub"])         # untouched, still flagged

    def test_file_dropped_straight_into_queue_is_gated_at_serve_time(self):
        self.server.store.queue_dir.joinpath("dropped.epub").write_bytes(make_epub("dropped", 1200))
        with self.assertLogs("sleepsync", level="WARNING") as logs:
            status = self.server.next("1", self.token)[0]
        self.assertEqual(status, 204)
        self.assertTrue(any("OVERSIZE dropped.epub" in m for m in logs.output))
        self.assertEqual(self.queue_names(), [])
        self.assertEqual(self.oversize_names(), ["dropped.epub"])

    def test_gate_does_not_starve_servable_files_behind_an_oversize_one(self):
        self.server.store.queue_dir.joinpath("00-huge.epub").write_bytes(make_epub("huge", 5000))
        self.enqueue("small.epub")
        status, _, body = self.server.next("1", self.token)
        self.assertEqual((status, body), (200, b"PK\x03\x04small.epub"))
        self.assertEqual(self.oversize_names(), ["00-huge.epub"])

    def test_oversize_flag_survives_a_restart(self):
        self.enqueue("big.epub", size=2000, expect="oversize")
        again = ssq.QueueStore(self.data_dir, max_bytes=1000)
        self.assertEqual([p.name for p in again.oversize_dir.iterdir()], ["big.epub"])
        self.assertEqual(again.pending(), [])

    def test_enqueue_cli_reports_oversize_and_exits_2(self):
        big = self.write_source("big.epub", size=1500)
        small = self.write_source("small.epub", "s", size=10)
        out = io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
            rc = ssq.main(["enqueue", "--data-dir", str(self.data_dir), "--max-bytes", "1000",
                           str(big), str(small)])
        self.assertEqual(rc, 2)
        self.assertIn("OVERSIZE  big.epub", out.getvalue())
        self.assertIn("Calibre Wireless", out.getvalue())
        self.assertIn("queued    small.epub", out.getvalue())
        self.assertEqual(self.queue_names(), ["small.epub"])
        self.assertEqual(self.oversize_names(), ["big.epub"])

    def test_source_that_grows_during_the_copy_is_still_gated(self):
        src = self.write_source("growing.epub", "g", size=10)
        real_copy = ssq.shutil.copyfile

        def growing_copy(s, d, **kw):
            real_copy(s, d, **kw)
            with open(d, "ab") as fh:
                fh.write(b"x" * 2000)

        with mock.patch.object(ssq.shutil, "copyfile", growing_copy), \
                self.assertLogs("sleepsync", level="WARNING"):
            status, name, _ = self.server.store.enqueue_file(src)
        self.assertEqual((status, name), ("oversize", "growing.epub"))
        self.assertEqual(self.oversize_names(), ["growing.epub"])

    def test_real_boundary_one_million_served_one_million_and_one_not(self):
        # The documented gate, against the device's real cap of 1,048,576 bytes.
        store = ssq.QueueStore(self.data_dir)                       # default 1,000,000
        ok = self.write_source("ok.epub", size=1_000_000)
        too_big = self.write_source("too-big.epub", size=1_000_001)
        self.assertEqual(store.enqueue_file(ok)[0], "queued")
        self.assertEqual(store.enqueue_file(too_big)[0], "oversize")
        self.assertEqual(store.pending()[0].stat().st_size, 1_000_000)
        self.assertLess(store.max_bytes, 1024 * 1024)

    def test_health_counts_oversize(self):
        self.enqueue("big.epub", size=3000, expect="oversize")
        with contextlib.redirect_stdout(io.StringIO()):
            status, _, body = self.server.get("/health")
        self.assertEqual(status, 200)
        self.assertIn(b'"oversize": 1', body)
        self.assertIn(b'"queued": 0', body)
