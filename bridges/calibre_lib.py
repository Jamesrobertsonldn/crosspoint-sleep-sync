"""Read a Calibre library's metadata.db (read-only, stdlib sqlite3).

Only the slice the bridges need: book id, title, timestamp (UTC, as
Calibre stores it), library-relative path, tags, and the on-disk file
for each format. The DB is opened read-only so a running Calibre is
never disturbed; a locked DB raises and the bridge simply retries on
its next scheduled run.
"""
from __future__ import annotations

import sqlite3
from pathlib import Path


def open_library(library: Path) -> sqlite3.Connection:
    db = Path(library) / "metadata.db"
    if not db.is_file():
        raise FileNotFoundError(f"no metadata.db under {library}")
    conn = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
    conn.row_factory = sqlite3.Row
    return conn


def iter_books(conn: sqlite3.Connection, library: Path):
    tags: dict[int, set[str]] = {}
    for row in conn.execute(
            "SELECT book, tags.name AS tag FROM books_tags_link "
            "JOIN tags ON tags.id = books_tags_link.tag"):
        tags.setdefault(row["book"], set()).add(row["tag"])
    formats: dict[int, dict[str, Path]] = {}
    for row in conn.execute("SELECT book, format, name FROM data"):
        formats.setdefault(row["book"], {})[row["format"]] = row["name"]
    for row in conn.execute("SELECT id, title, timestamp, path FROM books"):
        book_formats = {}
        for fmt, name in formats.get(row["id"], {}).items():
            book_formats[fmt] = Path(library) / row["path"] / f"{name}.{fmt.lower()}"
        yield {
            "id": row["id"],
            "title": row["title"],
            "timestamp": row["timestamp"],
            "tags": tags.get(row["id"], set()),
            "files": book_formats,
        }
