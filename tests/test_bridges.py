"""Bridge tests against a fixture Calibre library and the real queue CLI.

The fixture metadata.db carries the four tables the bridges read
(books, tags, books_tags_link, data) with Calibre's column shapes; the
book files are the same minimal EPUB stand-ins as the server suite.
Bridges run their real main() and hand files to the real server CLI as
a subprocess — what lands in the queue directory is the assertion.
"""
from __future__ import annotations

import sqlite3
import sys
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "bridges"))
sys.path.insert(0, str(ROOT / "tests"))

from helpers import TempDir, make_epub  # noqa: E402
import calibre_bridge  # noqa: E402
import news_bridge  # noqa: E402
import readeck_bridge  # noqa: E402


def ts(when: datetime) -> str:
    return when.strftime("%Y-%m-%d %H:%M:%S")


class FixtureLibrary:
    """A minimal but honest Calibre library on disk."""

    def __init__(self, root: Path):
        self.root = root
        root.mkdir(parents=True)
        self.conn = sqlite3.connect(root / "metadata.db")
        self.conn.executescript(
            "CREATE TABLE books (id INTEGER PRIMARY KEY, title TEXT, timestamp TEXT, path TEXT);"
            "CREATE TABLE tags (id INTEGER PRIMARY KEY, name TEXT);"
            "CREATE TABLE books_tags_link (book INTEGER, tag INTEGER);"
            "CREATE TABLE data (book INTEGER, format TEXT, name TEXT);"
            "INSERT INTO tags VALUES (1, 'News');"
        )
        self.next_id = 0

    def add_book(self, title: str, when: datetime, tags=(), marker=None) -> Path:
        self.next_id += 1
        book_id = self.next_id
        rel = f"Author/{title} ({book_id})"
        folder = self.root / rel
        folder.mkdir(parents=True)
        epub = folder / f"{title} - Author.epub"
        epub.write_bytes(make_epub(marker or title))
        self.conn.execute("INSERT INTO books VALUES (?, ?, ?, ?)",
                          (book_id, title, ts(when), rel))
        self.conn.execute("INSERT INTO data VALUES (?, 'EPUB', ?)", (book_id, f"{title} - Author"))
        for tag in tags:
            self.conn.execute("INSERT INTO books_tags_link VALUES (?, 1)", (book_id,))
        self.conn.commit()
        return epub

    def close(self):
        self.conn.close()


class BridgeTests(TempDir):
    def setUp(self):
        super().setUp()
        self.library = FixtureLibrary(self.tmp / "library")
        self.addCleanup(self.library.close)
        self.now = datetime.now(timezone.utc)

    def queue_names(self):
        q = self.data_dir / "queue"
        return sorted(p.name for p in q.iterdir()) if q.is_dir() else []

    # -- news bridge ---------------------------------------------------
    def test_news_bridge_hands_over_todays_issues_once(self):
        self.library.add_book("ProPublica", self.now - timedelta(hours=2), tags=("News",))
        self.library.add_book("The Intercept", self.now - timedelta(hours=2), tags=("News",))
        self.library.add_book("Old News", self.now - timedelta(days=3), tags=("News",))
        self.library.add_book("A Novel", self.now - timedelta(hours=1))
        argv = ["--library", str(self.library.root), "--data-dir", str(self.data_dir)]
        self.assertEqual(news_bridge.main(argv), 0)
        self.assertEqual(self.queue_names(), ["ProPublica - Author.epub", "The Intercept - Author.epub"])
        self.assertEqual(news_bridge.main(argv), 0)   # re-run: nothing twice
        self.assertEqual(len(self.queue_names()), 2)

    def test_news_bridge_dry_run_hands_over_nothing(self):
        self.library.add_book("ProPublica", self.now - timedelta(hours=1), tags=("News",))
        argv = ["--library", str(self.library.root), "--data-dir", str(self.data_dir), "--dry-run"]
        self.assertEqual(news_bridge.main(argv), 0)
        self.assertEqual(self.queue_names(), [])

    # -- calibre bridge --------------------------------------------------
    def test_calibre_bridge_first_run_is_not_a_flood(self):
        self.library.add_book("Old Book", self.now - timedelta(days=30))
        self.library.add_book("Older Book", self.now - timedelta(days=40))
        argv = ["--library", str(self.library.root), "--data-dir", str(self.data_dir)]
        self.assertEqual(calibre_bridge.main(argv), 0)
        self.assertEqual(self.queue_names(), [])
        self.library.add_book("Fresh Book", self.now + timedelta(minutes=1))
        self.assertEqual(calibre_bridge.main(argv), 0)
        self.assertEqual(self.queue_names(), ["Fresh Book - Author.epub"])

    def test_calibre_bridge_backfill_takes_the_most_recent(self):
        self.library.add_book("One", self.now - timedelta(days=3))
        self.library.add_book("Two", self.now - timedelta(days=2))
        self.library.add_book("Three", self.now - timedelta(days=1))
        argv = ["--library", str(self.library.root), "--data-dir", str(self.data_dir),
                "--backfill", "2"]
        self.assertEqual(calibre_bridge.main(argv), 0)
        self.assertEqual(self.queue_names(), ["Three - Author.epub", "Two - Author.epub"])

    def test_calibre_bridge_skips_news_books(self):
        self.library.add_book("ProPublica", self.now - timedelta(hours=1), tags=("News",))
        argv = ["--library", str(self.library.root), "--data-dir", str(self.data_dir),
                "--backfill", "5"]
        self.assertEqual(calibre_bridge.main(argv), 0)
        self.assertEqual(self.queue_names(), [])

    # -- readeck bridge --------------------------------------------------
    def test_readeck_bridge_dedupes_and_follows_changes(self):
        watch = self.tmp / "readeck-out"
        watch.mkdir()
        (watch / "article.epub").write_bytes(make_epub("v1"))
        argv = ["--watch-dir", str(watch), "--data-dir", str(self.data_dir)]
        self.assertEqual(readeck_bridge.main(argv), 0)
        self.assertEqual(self.queue_names(), ["article.epub"])
        self.assertEqual(readeck_bridge.main(argv), 0)   # unchanged: nothing new
        self.assertEqual(len(self.queue_names()), 1)
        (watch / "article.epub").write_bytes(make_epub("v2-longer"))
        self.assertEqual(readeck_bridge.main(argv), 0)   # changed: handed over again
        self.assertEqual(self.queue_names(), ["article-2.epub", "article.epub"])

    def test_readeck_bridge_missing_folder_is_a_quiet_noop(self):
        argv = ["--watch-dir", str(self.tmp / "nope"), "--data-dir", str(self.data_dir)]
        self.assertEqual(readeck_bridge.main(argv), 0)
        self.assertEqual(self.queue_names(), [])


if __name__ == "__main__":
    unittest.main()
