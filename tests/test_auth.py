"""Token check: the server is not an open file server on the LAN."""
from __future__ import annotations

import argparse
import contextlib
import hmac
import io
import logging
import os
import stat
from pathlib import Path
from unittest import mock

from helpers import ServerHarness, TempDir
import sleep_sync_queue as ssq


class AuthTests(TempDir):
    def test_missing_token_is_rejected(self):
        self.enqueue("secret.epub")
        status, _, body = self.server.get("/next?id=1")             # no header at all
        self.assertEqual((status, body), (401, b'{"error":"unauthorized"}'))
        self.assertEqual(self.queue_names(), ["secret.epub"])
        self.assertEqual(self.server.store.reservations(), {})

    def test_wrong_token_is_rejected(self):
        self.enqueue("secret.epub")
        self.assertEqual(self.server.next("1", b"wrong-token")[0], 401)
        self.assertEqual(self.queue_names(), ["secret.epub"])

    def test_correct_header_token_is_accepted(self):
        self.enqueue("book.epub")
        status, _, body = self.server.next("1", self.token)
        self.assertEqual((status, body), (200, b"PK\x03\x04book.epub"))

    def test_authorization_bearer_is_an_accepted_alternative(self):
        self.enqueue("book.epub")
        status, _, body = self.server.get("/next?id=1", self.token, bearer=True)
        self.assertEqual(status, 200)

    def test_health_needs_no_token_and_leaks_nothing_sensitive(self):
        self.enqueue("book.epub")
        status, _, body = self.server.get("/health")                # unauthenticated probe
        self.assertEqual(status, 200)
        self.assertIn(b'"queued": 1', body)
        self.assertNotIn(self.token, body)

    def test_comparison_is_constant_time(self):
        real = hmac.compare_digest
        with mock.patch.object(ssq.hmac, "compare_digest", wraps=real) as spy:
            self.server.next("1", self.token)
        self.assertEqual(spy.call_count, 1)
        self.assertEqual(spy.call_args.args[0], self.token)

    def test_rejection_is_logged_without_the_token(self):
        self.server.next("1", b"hunter2")
        logs = io.StringIO()
        handler = logging.StreamHandler(logs)
        logging.getLogger("sleepsync").addHandler(handler)
        try:
            with contextlib.redirect_stderr(io.StringIO()):
                self.server.next("1", b"hunter2")
        finally:
            logging.getLogger("sleepsync").removeHandler(handler)
        self.assertIn("401", logs.getvalue())
        self.assertNotIn("hunter2", logs.getvalue())
        self.assertNotIn(self.token.decode(), logs.getvalue())

    def test_404_for_unknown_paths_even_with_a_valid_token(self):
        status, _, _ = self.server.get("/queue/book.epub", self.token)   # no raw file serving
        self.assertEqual(status, 404)
        status, _, _ = self.server.get("/", self.token)
        self.assertEqual(status, 404)


class NoTokenOnLoopbackTests(TempDir):
    token = None

    def test_loopback_without_a_token_serves(self):
        self.enqueue("book.epub")
        self.assertEqual(self.server.next("1")[0], 200)


class StartupPolicyTests(TempDir):
    def serve_args(self, **over):
        base = dict(command="serve", data_dir=self.data_dir, max_bytes=ssq.DEFAULT_MAX_BYTES,
                    bind="0.0.0.0", port=0, token_file=None, no_token=True,
                    max_reservations=ssq.DEFAULT_MAX_RESERVATIONS, verbose=False)
        base.update(over)
        return argparse.Namespace(**base)

    def test_refuses_to_serve_on_a_lan_address_without_a_token(self):
        with contextlib.redirect_stderr(io.StringIO()) as err:
            rc = ssq.serve(self.serve_args())
        self.assertEqual(rc, 2)
        self.assertIn("refusing to serve files on 0.0.0.0 without a token", err.getvalue())

    def test_refuses_when_the_token_file_is_blank(self):
        blank = self.tmp / "blank.token"
        blank.write_text("\n")
        with contextlib.redirect_stderr(io.StringIO()):
            rc = ssq.serve(self.serve_args(no_token=False, token_file=blank))
        self.assertEqual(rc, 2)

    def test_token_file_is_created_once_with_mode_0600_and_reused(self):
        path = self.tmp / "data2" / "token"
        first = ssq.load_or_create_token(path)
        self.assertEqual(len(first), 32)
        self.assertEqual(stat.S_IMODE(os.stat(path).st_mode), 0o600)
        self.assertEqual(ssq.load_or_create_token(path), first)        # stable across restarts
        self.assertEqual(path.read_bytes().strip(), first)

    def test_env_var_overrides_the_token_file(self):
        path = self.tmp / "t.token"
        path.write_bytes(b"from-file\n")
        with mock.patch.dict(os.environ, {"SLEEP_SYNC_TOKEN": "from-env"}):
            self.assertEqual(ssq.load_or_create_token(path), b"from-env")

    def test_gen_token_prints_a_fresh_urlsafe_token(self):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            rc = ssq.main(["gen-token"])
        self.assertEqual(rc, 0)
        token = out.getvalue().strip()
        self.assertEqual(len(token), 32)
        self.assertTrue(all(c.isalnum() or c in "-_" for c in token))

    def test_loopback_binds_are_recognised(self):
        for b in ("127.0.0.1", "localhost", "::1"):
            self.assertTrue(ssq.is_loopback(b))
        for b in ("0.0.0.0", "100.64.0.9", "192.168.1.2"):
            self.assertFalse(ssq.is_loopback(b))


class SecondServerOnTheSameDataTests(TempDir):
    def test_a_restarted_server_still_requires_the_token(self):
        self.enqueue("book.epub")
        second = ServerHarness(self.token, self.data_dir)
        self.addCleanup(second.stop)
        self.assertEqual(second.next("1")[0], 401)
        self.assertEqual(second.next("1", self.token)[0], 200)
