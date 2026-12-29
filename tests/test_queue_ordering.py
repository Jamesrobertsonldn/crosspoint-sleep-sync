"""Queue ordering: oldest first means enqueue order; reservations and debris are skipped."""
from __future__ import annotations

import contextlib
import io
import os
import time

from helpers import TempDir, make_epub
import sleep_sync_queue as ssq


class QueueOrderingTests(TempDir):
    def test_serves_oldest_first_in_enqueue_order(self):
        self.enqueue("c.epub")
        self.enqueue("a.epub")
        self.enqueue("b.epub")
        got = [self.server.next(f"id{n}", self.token)[2] for n in range(3)]
        self.assertEqual(got, [b"PK\x03\x04c.epub", b"PK\x03\x04a.epub", b"PK\x03\x04b.epub"])

    def test_order_is_copy_time_not_source_mtime(self):
        old = self.write_source("old-source.epub")          # an ancient file on the Mac mini
        os.utime(old, (1_600_000_000, 1_600_000_000))
        new = self.write_source("new-source.epub")
        os.utime(new, (1_700_000_000, 1_700_000_000))
        self.server.store.enqueue_file(old)                # enqueued first ...
        self.server.store.enqueue_file(new)
        first = self.server.next("1", self.token)[2]
        self.assertEqual(first, b"PK\x03\x04old-source.epub")

    def test_pending_lists_unreserved_files_only(self):
        self.enqueue("a.epub")
        self.enqueue("b.epub")
        pick, replay = self.server.store.reserve("id-1")
        self.assertEqual(pick.name, "a.epub")
        self.assertFalse(replay)
        self.assertEqual(self.queue_names(), ["b.epub"])   # a is taken, still in queue/
        counts = self.server.store.counts()
        self.assertEqual((counts["queued"], counts["reserved"]), (1, 1))

    def test_completed_file_moves_to_served_and_leaves_the_queue(self):
        self.enqueue("only.epub")
        status, _, body = self.server.next("1", self.token)
        self.assertEqual((status, body), (200, b"PK\x03\x04only.epub"))
        self.assertEqual(self.queue_names(), [])
        self.assertEqual(self.served_names(), ["only.epub"])
        self.assertEqual(self.server.next("2", self.token)[0], 204)

    def test_dot_prefixed_files_in_queue_are_never_served(self):
        # enqueue writes ".tmp-*" then renames; a bridge that copies directly
        # should do the same. Anything dot-prefixed is invisible to the server.
        self.server.store.queue_dir.joinpath(".tmp-abcd-inflight.epub").write_bytes(b"PK\x03\x04half")
        self.server.store.queue_dir.joinpath(".hidden.epub").write_bytes(b"PK\x03\x04x")
        self.assertEqual(self.server.next("1", self.token)[0], 204)
        self.assertEqual(self.queue_names(), [])

    def test_name_collision_gets_a_fresh_name_and_identical_file_is_skipped(self):
        # Two DIFFERENT source files that share a basename (different folders):
        # write_source() alone cannot express this — it would overwrite.
        dir_a, dir_b = self.src_dir / "a", self.src_dir / "b"
        dir_a.mkdir(); dir_b.mkdir()
        daily1 = dir_a / "daily.epub"; daily1.write_bytes(make_epub("monday"))
        daily2 = dir_b / "daily.epub"; daily2.write_bytes(make_epub("tuesday"))
        self.assertEqual(self.server.store.enqueue_file(daily1)[:2], ("queued", "daily.epub"))
        self.assertEqual(self.server.store.enqueue_file(daily2)[:2], ("queued", "daily-2.epub"))
        self.assertEqual(self.server.store.enqueue_file(daily1)[:2], ("exists", "daily.epub"))
        self.assertEqual(self.queue_names(), ["daily.epub", "daily-2.epub"])

    def test_same_name_requeued_after_serving_keeps_both_records(self):
        self.enqueue("news.epub", "day1")
        self.server.next("1", self.token)
        self.enqueue("news.epub", "day2")                       # same name, new content
        self.server.next("2", self.token)
        self.assertEqual(self.served_names(), ["news-2.epub", "news.epub"])
        # each id still replays to its own copy
        self.assertEqual(self.server.next("1", self.token)[2], b"PK\x03\x04day1")
        self.assertEqual(self.server.next("2", self.token)[2], b"PK\x03\x04day2")

    def test_mtime_ties_break_on_name_deterministically(self):
        a = self.enqueue("b.epub")
        b = self.enqueue("a.epub")
        same = min(a.stat().st_mtime_ns, b.stat().st_mtime_ns)
        os.utime(a, ns=(same, same))
        os.utime(b, ns=(same, same))
        self.assertEqual(self.queue_names(), ["a.epub", "b.epub"])

    def test_listing_shows_queue_order_and_reserved_ids(self):
        self.enqueue("a.epub")
        self.enqueue("b.epub")
        self.server.store.reserve("abc-1")
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            rc = ssq.cmd_list(type("A", (), {"data_dir": self.data_dir, "max_bytes": self.max_bytes})())
        text = out.getvalue()
        self.assertEqual(rc, 0)
        self.assertIn("queue/ (2 waiting", text)
        self.assertLess(text.index("a.epub"), text.index("b.epub"))
        self.assertIn("reserved for id=abc-1", text)
        self.assertIn("oversize/ (0)", text)
