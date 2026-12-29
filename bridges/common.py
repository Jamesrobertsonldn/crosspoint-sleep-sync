"""Shared plumbing for the sleep-sync enqueue bridges.

A bridge finds EPUBs somewhere (a Calibre library, a folder) and hands
them to the queue server's own CLI:

    python3 sleep_sync_queue.py enqueue --data-dir DIR FILE...

so the server's rules (1 MB gate, name de-duplication, oversize routing)
apply identically no matter which bridge found the file. Bridges keep a
small JSON state file of what they have already handed over, so re-runs
are cheap and safe. Stdlib only.
"""
from __future__ import annotations

import hashlib
import json
import subprocess
import sys
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
DEFAULT_SERVER_CLI = REPO_ROOT / "server" / "sleep_sync_queue.py"


def load_state(path: Path) -> dict:
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}


def save_state(path: Path, state: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(state, indent=1, sort_keys=True), encoding="utf-8")
    tmp.replace(path)


def file_digest(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def run_enqueue(files: list[Path], data_dir: Path, server_cli: Path = DEFAULT_SERVER_CLI,
                dry_run: bool = False, log=print) -> int:
    """Hand files to the queue. Returns the number handed over.

    The CLI exits 2 when a file was oversize (kept aside for the Calibre
    Wireless route): that is a successful hand-over, not a failure.
    """
    if not files:
        return 0
    if dry_run:
        for f in files:
            log(f"DRY-RUN would enqueue {f}")
        return len(files)
    cmd = [sys.executable, str(server_cli), "enqueue", "--data-dir", str(data_dir),
           *[str(f) for f in files]]
    proc = subprocess.run(cmd, capture_output=True, text=True)
    for line in (proc.stdout + proc.stderr).splitlines():
        if line.strip():
            log(line)
    if proc.returncode not in (0, 2):
        raise RuntimeError(f"enqueue CLI failed ({proc.returncode}): {proc.stderr.strip()}")
    return len(files)
