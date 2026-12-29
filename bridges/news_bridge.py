#!/usr/bin/env python3
"""Enqueue today's Calibre news issues for sleep-sync.

Calibre's scheduled news downloads land in the library tagged "News"
with the fetch time as the book timestamp. This bridge finds News books
from the last 26 hours (the fetch is a morning job; the window simply
has to cover "since yesterday's run" without a timezone knife-edge),
and hands their EPUBs to the queue server. The Guardian is NOT in the
slate (removed 2026-12-29); the dailies are ProPublica, The Intercept
and Bellingcat, plus the weekly/monthly titles when they land.

State file: {"handed": {"<book id>:<timestamp>": "<file name>"}} —
a re-run hands over nothing twice.

    python3 news_bridge.py --library "~/Books/Calibre Library" \
        --data-dir ~/sleep-sync-data [--dry-run]
"""
from __future__ import annotations

import argparse
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from calibre_lib import iter_books, open_library  # noqa: E402
from common import load_state, run_enqueue, save_state  # noqa: E402

WINDOW = timedelta(hours=26)


def plan(library: Path, state: dict, now: datetime) -> list[Path]:
    cutoff = (now - WINDOW).strftime("%Y-%m-%d %H:%M:%S")
    handed = state.setdefault("handed", {})
    picks = []
    with open_library(library) as conn:
        for book in iter_books(conn, library):
            if "News" not in book["tags"]:
                continue
            if book["timestamp"] < cutoff:
                continue
            epub = book["files"].get("EPUB")
            if epub is None or not epub.is_file():
                continue
            key = f"{book['id']}:{book['timestamp']}"
            if key in handed:
                continue
            handed[key] = epub.name
            picks.append(epub)
    return picks


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--library", type=Path, required=True)
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--state", type=Path, default=None)
    ap.add_argument("--server-cli", type=Path, default=None)
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args(argv)
    state_path = args.state or args.data_dir / "news-bridge-state.json"
    state = load_state(state_path)
    picks = plan(args.library, state, datetime.now(timezone.utc))
    kwargs = {"server_cli": args.server_cli} if args.server_cli else {}
    n = run_enqueue(picks, args.data_dir, dry_run=args.dry_run, **kwargs)
    if not args.dry_run:
        save_state(state_path, state)
    print(f"news bridge: {n} issue(s) handed to the queue")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
