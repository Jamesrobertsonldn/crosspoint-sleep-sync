#!/usr/bin/env python3
"""Enqueue Readeck EPUB exports for sleep-sync.

The Readeck setup on the Mac mini exports articles as EPUB files into
a folder (the same drop that feeds the Calibre inbox). This bridge
watches that folder: any .epub whose name+content it has not seen is
handed to the queue server. A file that changes under the same name is
handed over again (the server gives it a fresh queue name).

State file: {"seen": {"<file name>": "<sha256>"}}

    python3 readeck_bridge.py --watch-dir ~/Books/readeck-out \
        --data-dir ~/sleep-sync-data [--dry-run]
"""
from __future__ import annotations

import argparse
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from common import file_digest, load_state, run_enqueue, save_state  # noqa: E402


def plan(watch_dir: Path, state: dict) -> list[Path]:
    seen = state.setdefault("seen", {})
    picks = []
    for epub in sorted(Path(watch_dir).glob("*.epub")):
        digest = file_digest(epub)
        if seen.get(epub.name) == digest:
            continue
        seen[epub.name] = digest
        picks.append(epub)
    return picks


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--watch-dir", type=Path, required=True)
    ap.add_argument("--data-dir", type=Path, required=True)
    ap.add_argument("--state", type=Path, default=None)
    ap.add_argument("--server-cli", type=Path, default=None)
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args(argv)
    if not args.watch_dir.is_dir():
        print(f"readeck bridge: watch dir {args.watch_dir} does not exist yet; nothing to do")
        return 0
    state_path = args.state or args.data_dir / "readeck-bridge-state.json"
    state = load_state(state_path)
    picks = plan(args.watch_dir, state)
    kwargs = {"server_cli": args.server_cli} if args.server_cli else {}
    n = run_enqueue(picks, args.data_dir, dry_run=args.dry_run, **kwargs)
    if not args.dry_run:
        save_state(state_path, state)
    print(f"readeck bridge: {n} article(s) handed to the queue")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
