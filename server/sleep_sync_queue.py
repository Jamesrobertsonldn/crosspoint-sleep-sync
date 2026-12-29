#!/usr/bin/env python3
"""CrossPoint Sleep Sync queue server.

Serves queued EPUBs to a CrossPoint reader, oldest first, one file per
request, over a token-protected HTTP endpoint. Python 3 standard library
only; no dependencies.

The reader's ``sleep.enter`` download handler (see plugin/device.json) makes
exactly one request per sleep::

    GET /next?id=<event.id>
    X-Sync-Token: <shared token>

Responses:

    200  the oldest queued file, streamed (Content-Length, application/epub+zip)
    204  nothing queued: the device clears the event and sleeps
    401  missing or wrong token
    404  any other path

Dedupe: the server reserves ``event.id -> file`` before streaming and replays
the same file if the same id arrives again, so a delivery that completed on
the server but failed on the device (cancelled inside the 15 s window, SD
rename failure) never consumes the next book.

Data directory layout (``--data-dir``)::

    queue/      waiting files, servable
    served/     files whose response completed at least once
    oversize/   files over --max-bytes; never served, kept for Calibre Wireless
    state.json  {"version": 1, "reservations": {"<event id>": {"file", "served", "ts"}}}
    token       the shared token, generated on first start (never commit it)

Subcommands: serve, enqueue, list, gen-token. Run with ``--help``.
"""
from __future__ import annotations

import argparse
import hashlib
import hmac
import json
import logging
import os
import re
import secrets
import shutil
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, quote, urlsplit

VERSION = "1.0.0"
LOG = logging.getLogger("sleepsync")

# The reader's download handler caps a response at 1 MiB (1024 * 1024 bytes,
# MAX_EVENT_DOWNLOAD in PluginEvents.cpp) and fails the whole transfer past
# it. Stay under that with a margin.
DEFAULT_MAX_BYTES = 1_000_000
# Reservations are kept so a replayed event id re-serves the same file. The
# device's outbox holds 4 KB (roughly 40 sleep.enter lines), so 2048 entries
# is about fifty times more history than any retry could need.
DEFAULT_MAX_RESERVATIONS = 2048
# Event ids look like "3fa9c21b-7" (a boot nonce and a counter). Anything
# else is served without dedupe: pre-id firmware substitutes {event.id} as
# empty and older manifests send the literal "{event.id}".
MAX_ID_LEN = 128
_UNUSABLE_ID = re.compile(r"[{}\s\x00-\x1f\x7f]")

QUEUE_DIR = "queue"
SERVED_DIR = "served"
OVERSIZE_DIR = "oversize"
STATE_FILE = "state.json"
TOKEN_FILE = "token"
CHUNK = 64 * 1024
READER_EXTENSIONS = (".epub", ".txt", ".md", ".xtc")


def default_data_dir() -> Path:
    env = os.environ.get("SLEEP_SYNC_DATA_DIR")
    if env:
        return Path(env).expanduser()
    return Path(__file__).resolve().parent.parent / "sleep-sync-data"


def classify_event_id(raw: str | None) -> str | None:
    """Return the id to dedupe on, or None when the id cannot be trusted.

    An empty id, an unsubstituted template, or anything with whitespace or
    control characters is treated as anonymous: the request is served, but
    without a reservation. That keeps older firmware working (at-least-once,
    no dedupe) instead of rejecting it and making the device retry forever.
    """
    if not raw or len(raw) > MAX_ID_LEN or _UNUSABLE_ID.search(raw):
        return None
    return raw


class QueueStore:
    """Filesystem-backed queue: queue/ -> served/, oversize/, state.json.

    All mutating operations take ``self.lock`` so concurrent requests with
    different event ids reserve different files.
    """

    def __init__(self, data_dir: Path | str, max_bytes: int = DEFAULT_MAX_BYTES,
                 max_reservations: int = DEFAULT_MAX_RESERVATIONS):
        self.root = Path(data_dir)
        self.max_bytes = max_bytes
        self.max_reservations = max_reservations
        self.lock = threading.RLock()
        for name in (QUEUE_DIR, SERVED_DIR, OVERSIZE_DIR):
            (self.root / name).mkdir(parents=True, exist_ok=True)
        self._state = self._load_state()

    # -- paths -----------------------------------------------------------
    @property
    def queue_dir(self) -> Path:
        return self.root / QUEUE_DIR

    @property
    def served_dir(self) -> Path:
        return self.root / SERVED_DIR

    @property
    def oversize_dir(self) -> Path:
        return self.root / OVERSIZE_DIR

    # -- state -----------------------------------------------------------
    def _load_state(self) -> dict:
        empty = {"version": 1, "reservations": {}}
        path = self.root / STATE_FILE
        if not path.exists():
            return empty
        try:
            with path.open(encoding="utf-8") as fh:
                state = json.load(fh)
            reservations = state["reservations"]
            if not isinstance(reservations, dict):
                raise ValueError("reservations is not an object")
        except (OSError, ValueError, KeyError, TypeError) as exc:
            LOG.warning("%s unreadable (%s); starting with no reservations", STATE_FILE, exc)
            return empty
        clean = {}
        for event_id, entry in reservations.items():
            if (isinstance(entry, dict) and isinstance(entry.get("file"), str)
                    and Path(entry["file"]).name == entry["file"]):
                clean[event_id] = {"file": entry["file"], "served": bool(entry.get("served")),
                                   "ts": int(entry.get("ts") or 0)}
            else:
                LOG.warning("dropping malformed reservation %r", event_id)
        return {"version": 1, "reservations": clean}

    def _save_state(self) -> None:
        tmp = self.root / (STATE_FILE + ".tmp")
        with tmp.open("w", encoding="utf-8") as fh:
            json.dump(self._state, fh, indent=1, sort_keys=True)
            fh.write("\n")
        os.replace(tmp, self.root / STATE_FILE)

    def _evict(self) -> None:
        """Bound state growth: drop the oldest *served* reservations first.

        In-flight (unserved) reservations are never evicted; they are what a
        retry needs. At the default size this never triggers for a single
        reader, and it only matters after the device's own 4 KB outbox has
        long since forgotten the id.
        """
        reservations = self._state["reservations"]
        if len(reservations) <= self.max_reservations:
            return
        served = sorted((e["ts"], k) for k, e in reservations.items() if e["served"])
        while len(reservations) > self.max_reservations and served:
            _, key = served.pop(0)
            del reservations[key]

    def reservations(self) -> dict:
        with self.lock:
            return {k: dict(v) for k, v in self._state["reservations"].items()}

    # -- helpers ---------------------------------------------------------
    @staticmethod
    def _servable(path: Path) -> bool:
        # Dot-prefixed names are in-progress copies (enqueue writes .tmp-*
        # then renames) or debris; never served.
        return path.is_file() and not path.name.startswith(".")

    def _unique_name(self, directory: Path, name: str) -> Path:
        candidate = directory / name
        if not candidate.exists():
            return candidate
        stem, suffix = os.path.splitext(name)
        for n in range(2, 10_000):
            candidate = directory / f"{stem}-{n}{suffix}"
            if not candidate.exists():
                return candidate
        raise RuntimeError(f"cannot find a free name for {name} in {directory}")

    def _gate_oversize(self) -> list[tuple[str, int]]:
        """Move queued files over max_bytes to oversize/; they are never served.

        enqueue already routes oversize files there; this catches files that
        a bridge copied straight into queue/.
        """
        moved = []
        for path in sorted(self.queue_dir.iterdir()):
            if not self._servable(path):
                continue
            size = path.stat().st_size
            if size <= self.max_bytes:
                continue
            target = self._unique_name(self.oversize_dir, path.name)
            path.rename(target)
            moved.append((path.name, size))
            LOG.warning("OVERSIZE %s (%d bytes > %d): moved to %s/, use the Calibre "
                        "Wireless route for this book", path.name, size, self.max_bytes, OVERSIZE_DIR)
        return moved

    def _queue_files(self) -> list[Path]:
        files = [p for p in self.queue_dir.iterdir() if self._servable(p)]
        files.sort(key=lambda p: (p.stat().st_mtime_ns, p.name))
        return files

    def pending(self) -> list[Path]:
        """Servable, unreserved files, oldest first (enqueue order).

        Only UNserved reservations take a name out of the queue: a served
        reservation's file lives in served/, and a new queue file may
        legitimately reuse the same name (tomorrow's news.epub).
        """
        with self.lock:
            self._gate_oversize()
            taken = {e["file"] for e in self._state["reservations"].values() if not e["served"]}
            return [p for p in self._queue_files() if p.name not in taken]

    def counts(self) -> dict:
        with self.lock:
            taken = {e["file"] for e in self._state["reservations"].values() if not e["served"]}
            queued = sum(1 for p in self._queue_files() if p.name not in taken)
            return {
                "queued": queued,
                "served": sum(1 for p in self.served_dir.iterdir() if self._servable(p)),
                "oversize": sum(1 for p in self.oversize_dir.iterdir() if self._servable(p)),
                "reserved": len(self._state["reservations"]),
            }

    # -- the two steps of a delivery -------------------------------------
    def reserve(self, event_id: str | None) -> tuple[Path, bool] | None:
        """Pick the file for this request and remember it under ``event_id``.

        Returns ``(path, replay)`` or None when nothing is queued. A replayed
        id returns the file it was reserved for, from served/ (its earlier
        response completed) or queue/ (it did not).
        """
        with self.lock:
            reservations = self._state["reservations"]
            if event_id is not None and event_id in reservations:
                entry = reservations[event_id]
                for directory in (self.served_dir, self.queue_dir):
                    candidate = directory / entry["file"]
                    if candidate.is_file():
                        return candidate, True
                LOG.warning("reservation %s points at missing %s; forgetting it", event_id, entry["file"])
                del reservations[event_id]
                self._save_state()
            files = self.pending()
            if not files:
                return None
            path = files[0]
            if event_id is not None:
                reservations[event_id] = {"file": path.name, "served": False, "ts": int(time.time())}
                self._evict()
                self._save_state()
                LOG.info("reserved %s for id=%s (%d bytes)", path.name, event_id, path.stat().st_size)
            else:
                LOG.info("reserved %s for an anonymous request (%d bytes)", path.name, path.stat().st_size)
            return path, False

    def complete(self, path: Path, event_id: str | None) -> Path:
        """The response finished: queue/<f> moves to served/, the reservation is marked."""
        with self.lock:
            final = path
            if path.parent == self.queue_dir:
                final = self._unique_name(self.served_dir, path.name)
                path.rename(final)
            entry = self._state["reservations"].get(event_id) if event_id is not None else None
            if entry is not None:
                entry["file"] = final.name
                entry["served"] = True
                self._save_state()
            return final

    # -- enqueue (CLI) ----------------------------------------------------
    def enqueue_file(self, src: Path) -> tuple[str, str, int]:
        """Copy ``src`` in. Returns ("queued"|"oversize"|"exists", name, size).

        Files over max_bytes go straight to oversize/ and are flagged in the
        log for the manual Calibre Wireless route. The copy lands under a
        dot-prefixed temporary name and is renamed into place, so the server
        never sees a half-written file. mtime is the copy time, so "oldest
        first" means enqueue order.
        """
        src = Path(src)
        size = src.stat().st_size
        with self.lock:
            existing = self.queue_dir / src.name
            if existing.is_file() and existing.stat().st_size == size and _same_content(src, existing):
                return "exists", src.name, size
            destination = self.oversize_dir if size > self.max_bytes else self.queue_dir
            target = self._unique_name(destination, src.name)
            tmp = destination / f".tmp-{secrets.token_hex(4)}-{target.name}"
            try:
                shutil.copyfile(src, tmp)
                size = tmp.stat().st_size  # the source may have grown during the copy
                if size > self.max_bytes and destination == self.queue_dir:
                    tmp.replace(self._unique_name(self.oversize_dir, target.name))
                    status = "oversize"
                else:
                    tmp.replace(target)
                    status = "oversize" if destination == self.oversize_dir else "queued"
            except BaseException:
                tmp.unlink(missing_ok=True)
                raise
        if status == "oversize":
            LOG.warning("OVERSIZE %s (%d bytes > %d): kept in %s/, use the Calibre Wireless route",
                        target.name, size, self.max_bytes, OVERSIZE_DIR)
        return status, target.name, size

    def listing(self) -> dict:
        with self.lock:
            reserved = {e["file"]: k for k, e in self._state["reservations"].items()}
            queue = [(p, reserved.get(p.name)) for p in self._queue_files()]
            return {
                "queue": queue,
                "served": sorted(p.name for p in self.served_dir.iterdir() if self._servable(p)),
                "oversize": [(p.name, p.stat().st_size) for p in sorted(self.oversize_dir.iterdir())
                             if self._servable(p)],
                "max_bytes": self.max_bytes,
            }


def _same_content(a: Path, b: Path) -> bool:
    def digest(path: Path) -> str:
        h = hashlib.sha256()
        with path.open("rb") as fh:
            for chunk in iter(lambda: fh.read(CHUNK), b""):
                h.update(chunk)
        return h.hexdigest()
    return digest(a) == digest(b)


# -- HTTP -------------------------------------------------------------------
class QueueHTTPServer(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, address, handler, store: QueueStore, token: bytes | None):
        super().__init__(address, handler)
        self.store = store
        self.token = token


class QueueHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = f"SleepSyncQueue/{VERSION}"
    sys_version = ""
    server: QueueHTTPServer

    def address_string(self) -> str:  # no reverse DNS on the hot path
        return self.client_address[0]

    def log_message(self, fmt, *args):  # route logs are written explicitly; keep quiet
        LOG.debug("%s %s", self.address_string(), fmt % args)

    def _send(self, status: int, body: bytes = b"", content_type: str = "application/json") -> None:
        self.send_response(status)
        if status != 204:
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        if body and status != 204:
            self.wfile.write(body)
        self.close_connection = True

    def _authorized(self) -> bool:
        token = self.server.token
        if token is None:
            return True
        presented = self.headers.get("X-Sync-Token")
        if presented is None:
            bearer = self.headers.get("Authorization", "")
            if bearer[:7].lower() == "bearer ":
                presented = bearer[7:].strip()
        return bool(presented) and hmac.compare_digest(presented.encode("utf-8"), token)

    def do_GET(self) -> None:
        parts = urlsplit(self.path)
        route = parts.path.rstrip("/") or "/"
        if route == "/health":
            return self._health()
        if route != "/next":
            return self._send(404, b'{"error":"not found"}')
        if not self._authorized():
            LOG.warning("GET /next from %s -> 401 (missing or wrong token)", self.address_string())
            return self._send(401, b'{"error":"unauthorized"}')
        query = parse_qs(parts.query, keep_blank_values=True)
        raw_id = (query.get("id") or [""])[0]
        return self._next(raw_id)

    def _health(self) -> None:
        body = json.dumps({"ok": True, **self.server.store.counts()}).encode()
        self._send(200, body)

    def _next(self, raw_id: str) -> None:
        event_id = classify_event_id(raw_id)
        if event_id is None:
            LOG.warning("request id=%r is not a usable event id; serving without dedupe "
                        "(firmware without {event.id}?)", raw_id[:64])
        pick = self.server.store.reserve(event_id)
        if pick is None:
            LOG.info("GET /next id=%s -> 204 (queue empty)", raw_id or "-")
            return self._send(204)
        path, replay = pick
        size = path.stat().st_size
        label = raw_id or "-"
        try:
            self.send_response(200)
            self.send_header("Content-Type", "application/epub+zip")
            self.send_header("Content-Length", str(size))
            self.send_header("X-Sync-Filename", quote(path.name))
            self.send_header("Connection", "close")
            self.end_headers()
            self.close_connection = True
            with path.open("rb") as fh:
                for chunk in iter(lambda: fh.read(CHUNK), b""):
                    self.wfile.write(chunk)
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError, OSError) as exc:
            # The response did not complete: the file stays where it is and
            # the reservation is kept, so a retry of the same id serves it again.
            LOG.warning("GET /next id=%s -> client went away (%s) during %s; kept for retry",
                        label, type(exc).__name__, path.name)
            return
        final = self.server.store.complete(path, event_id)
        LOG.info("GET /next id=%s -> 200 %s (%d bytes)%s", label, final.name, size,
                 " replay" if replay else "")


# -- token + serve ------------------------------------------------------------
def load_or_create_token(token_file: Path | None) -> bytes | None:
    env = os.environ.get("SLEEP_SYNC_TOKEN")
    if env:
        return env.encode("utf-8")
    path = token_file or default_data_dir() / TOKEN_FILE
    if path.exists():
        value = path.read_bytes().strip()
        return value or None
    path.parent.mkdir(parents=True, exist_ok=True)
    value = secrets.token_urlsafe(24).encode("ascii")
    path.write_bytes(value + b"\n")
    os.chmod(path, 0o600)
    LOG.info("generated a new shared token at %s; copy it into the plugin's config.json", path)
    return value


def is_loopback(bind: str) -> bool:
    return bind in ("127.0.0.1", "localhost", "::1")


def serve(args: argparse.Namespace) -> int:
    store = QueueStore(args.data_dir, args.max_bytes, args.max_reservations)
    token = None
    if not args.no_token:
        token = load_or_create_token(Path(args.token_file) if args.token_file else store.root / TOKEN_FILE)
    if token is None and not is_loopback(args.bind):
        print(f"refusing to serve files on {args.bind} without a token: --no-token is only "
              f"allowed on loopback", file=sys.stderr)
        return 2
    httpd = QueueHTTPServer((args.bind, args.port), QueueHandler, store, token)
    LOG.info("sleep-sync queue server %s on http://%s:%d  data=%s  token=%s  max_bytes=%d",
             VERSION, args.bind, args.port, store.root, "required" if token else "disabled",
             store.max_bytes)
    try:
        httpd.serve_forever()
    except KeyboardInterrupt:
        LOG.info("shutting down")
    finally:
        httpd.server_close()
    return 0


# -- CLI ----------------------------------------------------------------------
def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="sleep_sync_queue",
                                     description="CrossPoint Sleep Sync queue server (stdlib only).")
    parser.add_argument("-v", "--verbose", action="store_true", help="debug logging")
    sub = parser.add_subparsers(dest="command", required=True)

    def data_options(p: argparse.ArgumentParser) -> None:
        p.add_argument("--data-dir", type=Path, default=default_data_dir(),
                       help="queue/ served/ oversize/ state.json live here (default: %(default)s)")
        p.add_argument("--max-bytes", type=int, default=DEFAULT_MAX_BYTES,
                       help="files larger than this are never served (default: %(default)s)")

    s = sub.add_parser("serve", help="run the queue server")
    data_options(s)
    s.add_argument("--bind", default="127.0.0.1",
                   help="address to listen on; use a LAN/tailnet address to reach the reader "
                        "(default: %(default)s)")
    s.add_argument("--port", type=int, default=8788)
    s.add_argument("--token-file", type=Path, default=None,
                   help=f"shared token file (default: <data-dir>/{TOKEN_FILE}; created on first start). "
                        f"Env SLEEP_SYNC_TOKEN overrides the file.")
    s.add_argument("--no-token", action="store_true",
                   help="serve without a token (loopback only; refused on other binds)")
    s.add_argument("--max-reservations", type=int, default=DEFAULT_MAX_RESERVATIONS,
                   help="event ids remembered for dedupe (default: %(default)s)")

    e = sub.add_parser("enqueue", help="copy EPUB file(s) into the queue")
    data_options(e)
    e.add_argument("files", nargs="+", type=Path, metavar="EPUB")
    e.epilog = "exit 0: all queued; 2: at least one file was oversize (kept aside, not queued); 1: error"

    l = sub.add_parser("list", help="show the queue, served and oversize folders")
    data_options(l)

    sub.add_parser("gen-token", help="print a fresh shared token for config.json")
    return parser


def cmd_enqueue(args: argparse.Namespace) -> int:
    store = QueueStore(args.data_dir, args.max_bytes)
    rc = 0
    for src in args.files:
        if not src.is_file():
            LOG.error("not a file: %s", src)
            rc = 1
            continue
        status, name, size = store.enqueue_file(src)
        if status == "queued":
            print(f"queued    {name}  ({size} bytes)  <- {src}")
            if src.suffix.lower() not in READER_EXTENSIONS:
                print(f"  note: .{src.suffix.lstrip('.')} is not a reader extension "
                      f"{'/'.join(READER_EXTENSIONS)}; the device will save it but not list it",
                      file=sys.stderr)
        elif status == "oversize":
            print(f"OVERSIZE  {name}  ({size} bytes > {store.max_bytes})  kept in oversize/, "
                  f"send it with Calibre Wireless  <- {src}")
            rc = 2
        else:
            print(f"skipped   {name}: already queued with the same content  <- {src}")
    return rc


def cmd_list(args: argparse.Namespace) -> int:
    store = QueueStore(args.data_dir, args.max_bytes)
    listing = store.listing()
    print(f"data dir: {store.root}   (max {store.max_bytes} bytes per file)")
    print(f"queue/ ({len(listing['queue'])} waiting, oldest first):")
    for path, reserved_for in listing["queue"]:
        stamp = time.strftime("%Y-%m-%d %H:%M:%S", time.localtime(path.stat().st_mtime))
        note = f"   reserved for id={reserved_for}" if reserved_for else ""
        print(f"  {stamp}  {path.stat().st_size:>9} B  {path.name}{note}")
    print(f"served/ ({len(listing['served'])}):")
    for name in listing["served"]:
        print(f"  {name}")
    print(f"oversize/ ({len(listing['oversize'])}) -> Calibre Wireless:")
    for name, size in listing["oversize"]:
        print(f"  {name}  ({size} bytes)")
    return 0


def cmd_gen_token(_: argparse.Namespace) -> int:
    print(secrets.token_urlsafe(24))
    return 0


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    logging.basicConfig(level=logging.DEBUG if args.verbose else logging.INFO,
                        format="%(asctime)s %(levelname)-7s %(message)s", datefmt="%Y-%m-%d %H:%M:%S")
    if args.command == "serve":
        return serve(args)
    if args.command == "enqueue":
        return cmd_enqueue(args)
    if args.command == "list":
        return cmd_list(args)
    return cmd_gen_token(args)


if __name__ == "__main__":
    sys.exit(main())
