"""Empty queue: the device must spend one request and keep a clean outbox.

The alternative, a 404, is a failed delivery in the firmware's eyes: the
sleep.enter line stays in the 4 KB outbox and is retried on every drain, so
each night without a book adds a line and burns drain budget for nothing.
A 204 counts as delivered (SecureHttpClient treats 204 as body-complete and
PluginEvents swaps the empty .part into dest and clears the line). The
zero-length file that leaves behind is skipped by the Library walk.
"""
from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

from helpers import DeviceSimulator, TempDir


class EmptyQueueTests(TempDir):
    def test_empty_queue_returns_204_with_no_body_and_no_content_length(self):
        status, headers, body = self.server.next("0000abcd-1", self.token)
        self.assertEqual((status, body), (204, b""))
        self.assertNotIn("content-length", headers)
        self.assertEqual(headers["connection"], "close")

    def test_204_leaves_the_data_directory_untouched(self):
        self.server.next("1", self.token)
        self.assertEqual(self.queue_names(), [])
        self.assertEqual(self.served_names(), [])
        state = json.loads((self.data_dir / "state.json").read_text()) if \
            (self.data_dir / "state.json").exists() else {"reservations": {}}
        self.assertEqual(state["reservations"], {})

    def test_after_an_empty_answer_the_next_enqueue_is_served(self):
        self.assertEqual(self.server.next("1", self.token)[0], 204)
        self.enqueue("later.epub")
        status, _, body = self.server.next("2", self.token)
        self.assertEqual((status, body), (200, b"PK\x03\x04later.epub"))

    def test_device_spends_exactly_one_request_and_clears_the_line_on_204(self):
        sd = self.tmp / "sd"
        (sd / "Books" / "Sync").mkdir(parents=True)
        device = DeviceSimulator(sd, config={"server": self.server.base, "token": self.token.decode()})
        event_id = device.queue_event("sleep.enter")
        report = device.drain()
        self.assertEqual(report, {"delivered": 1, "stalled": False, "remaining": 0})
        self.assertEqual(len(device.requests), 1)
        dest = sd / "Books" / "Sync" / f"{event_id}.epub"
        self.assertTrue(dest.is_file())
        self.assertEqual(dest.stat().st_size, 0)            # the firmware commits the empty .part
        self.assertEqual(device.library_listing(), [])       # and the Library skips zero-length books
        self.assertEqual([p.name for p in (sd / "Books" / "Sync").iterdir()], [f"{event_id}.epub"])
        self.assertFalse(device.queued_lines())

    def test_contrast_a_404_would_accumulate_lines_and_retry_every_sleep(self):
        # Same device, pointed at a server that answers 404 when empty: every
        # sleep leaves its line queued, so the outbox grows and each drain
        # spends its request on a retry that cannot succeed.
        class NotFound(BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()

            def log_message(self, *a):
                pass

        stub = HTTPServer(("127.0.0.1", 0), NotFound)
        threading.Thread(target=stub.serve_forever, daemon=True).start()
        self.addCleanup(stub.server_close)
        self.addCleanup(stub.shutdown)
        sd = self.tmp / "sd404"
        (sd / "Books" / "Sync").mkdir(parents=True)
        device = DeviceSimulator(sd, config={"server": f"http://127.0.0.1:{stub.server_address[1]}",
                                             "token": "x"})
        for _ in range(3):                                   # three nights, nothing queued
            device.queue_event("sleep.enter")
            report = device.drain()
            self.assertTrue(report["stalled"])
            self.assertEqual(report["delivered"], 0)
        self.assertEqual(len(device.queued_lines()), 3)      # outbox grows by one line per sleep
        self.assertEqual(len(device.requests), 3)            # one wasted request per sleep
        self.assertEqual([p.name for p in (sd / "Books" / "Sync").iterdir()], [])
