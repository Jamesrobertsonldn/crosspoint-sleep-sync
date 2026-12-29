"""End-to-end dedupe through the device simulator.

The firmware's delivery is at-least-once: a sleep.enter line whose download
was interrupted (or whose acknowledgement was lost) is delivered again on a
later drain with the SAME event id. The server must replay the same book for
that id — never advance the queue, never lose a book — and a fresh id must
move on to the next book. This drives the real plugin device.json through
the DeviceSimulator against the real HTTP server.
"""
from __future__ import annotations

from helpers import DeviceSimulator, TempDir, make_epub


class DedupeEndToEndTests(TempDir):
    def setUp(self):
        super().setUp()
        self.sd = self.tmp / "sd"
        (self.sd / "Books" / "Sync").mkdir(parents=True)
        self.device = DeviceSimulator(
            self.sd,
            config={"server": self.server.base, "token": self.token.decode()},
        )

    def drain_event(self, event_id: str):
        self.device.queue_event("sleep.enter", event_id=event_id)
        return self.device.drain()

    def dest_bytes(self, event_id: str) -> bytes:
        return (self.sd / "Books" / "Sync" / f"{event_id}.epub").read_bytes()

    def test_replayed_event_id_gets_the_same_book_and_the_queue_does_not_advance(self):
        self.enqueue("first.epub", "first")
        self.enqueue("second.epub", "second")

        report = self.drain_event("evt-0001")
        self.assertEqual(report["delivered"], 1)
        self.assertEqual(self.dest_bytes("evt-0001"), make_epub("first"))
        self.assertEqual(self.queue_names(), ["second.epub"])
        self.assertEqual(self.served_names(), ["first.epub"])

        # At-least-once replay: same event id arrives again on a later drain.
        report = self.drain_event("evt-0001")
        self.assertEqual(report["delivered"], 1)
        self.assertEqual(self.dest_bytes("evt-0001"), make_epub("first"))
        self.assertEqual(self.queue_names(), ["second.epub"])   # not advanced
        self.assertEqual(self.served_names(), ["first.epub"])   # no duplicate

        # A fresh event id moves on to the next book.
        self.drain_event("evt-0002")
        self.assertEqual(self.dest_bytes("evt-0002"), make_epub("second"))
        self.assertEqual(self.queue_names(), [])

    def test_event_after_the_queue_empties_costs_one_request_and_no_library_entry(self):
        self.enqueue("only.epub", "only")
        self.drain_event("evt-0001")
        self.assertIn("evt-0001.epub", [p.split("/")[-1] for p in self.device.library_listing()])

        before = len(self.device.requests)
        report = self.drain_event("evt-0002")
        self.assertEqual(report["delivered"], 1)
        self.assertEqual(len(self.device.requests), before + 1)  # exactly one request
        # The 204 leaves a zero-length file at dest; the Library walk skips it.
        self.assertEqual(self.dest_bytes("evt-0002"), b"")
        self.assertNotIn("evt-0002.epub", [p.split("/")[-1] for p in self.device.library_listing()])
