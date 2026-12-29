#!/usr/bin/env python3
"""Enqueue newly added Calibre books for sleep-sync.

Watches the library for books added since the last run (News-tagged
books are the news bridge's job and are skipped here) and hands their
EPUBs to the queue server. Loan EPUBs fulfilled through Calibre are
ordinary library books as far as this bridge can tell: they are queued
like any other, and they stop opening on the reader when the loan
expires — the licence lives inside the file, the queue changes nothing.

First run: records the current high-water mark and enqueues NOTHING
(the whole existing library is not a backlog). Use --backfill N to
enqueue the N most recently added books on the first run.

State file: {"last_seen": "<timestamp>", "ids_at_last_seen": [ids]}

    python3 calibre_bridge.py --library "~/Books/Calibre Library" \
        --data-dir ~/sleep-sync-data [--backfill 5] [--dry-run]
"""
from __future__ import annotations

import argparse
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from calibre_lib import iter_books, open_library  # noqa: E402
from common import load_state, run_enqueue, save_state  # noqa: E402


def collect(library: Path):
    with open_library(library) as conn:
        books = [b for b in iter_books(conn, library)
                 if "News" not in b["tags"] and "EPUB" in b["files"]
                 and b["files"]["EPUB"].is_file()]
    books.sort(key=lambda b: (b["timestamp"], b["id"]))
    return books


def plan(library: Path, state: dict, backfill: int = 0) -> list[Path]:
    books = collect(library)
    if not books:
        return []
    newest = books[-1]["timestamp"]
    if "last_seen" not in state:
        state["last_seen"] = newest
        state["ids_at_last_seen"] = [b["id"] for b in books if b["timestamp"] == newest]
        return [b["files"]["EPUB"] for b in books[-backfill:]] if backfill else []
    last_seen, seen_ids = state["last_seen"], set(state.get("ids_at_last_seen", []))
    fresh = [b for b in books
             if b["timestamp"] > last_seen
             or (b["timestamp"] == last_seen and b["id"] not in seen_ids)]
    if fresh:
        newest = fresh[-1]["timestamp"]
        state["last_seen"] = newest
        state["ids_at_last_seen"] = [b["id"] for b in books if b["timestamp"] == newest]
    return [b["files"]["EPUB"] for b in fresh]


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--library", type=Path, required=True)
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--state", type=Path, default=None)
    ap.add_argument("--server-cli", type=Path, default=None)
    ap.add_argument("--backfill", type=int, default=0)
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args(argv)
    state_path = args.state or args.data_dir / "calibre-bridge-state.json"
    state = load_state(state_path)
    picks = plan(args.library, state, backfill=args.backfill)
    kwargs = {"server_cli": args.server_cli} if args.server_cli else {}
    n = run_enqueue(picks, args.data_dir, dry_run=args.dry_run, **kwargs)
    if not args.dry_run:
        save_state(state_path, state)
    print(f"calibre bridge: {n} book(s) handed to the queue")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
