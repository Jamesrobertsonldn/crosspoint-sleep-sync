"""Shared helpers for the sleep-sync test suite.

What remains here after the server moved to Go: the EPUB stand-in
maker and the DeviceSimulator — a faithful replay of the firmware's
event drain (crosspoint-reader src/util/PluginEvents.cpp), used by
the integration tests to drive the real Go server binary over HTTP
exactly the way the reader will.
"""
from __future__ import annotations

import http.client
import json
import re
from pathlib import Path
from urllib.parse import urlsplit

ROOT = Path(__file__).resolve().parent.parent
DEVICE_JSON = ROOT / "plugin" / "device.json"


# A minimal stand-in for an EPUB: the ZIP local-file-header magic the
# reader's EPUB parser looks for, plus a marker so tests can tell
# files apart.
def make_epub(marker: str, size: int | None = None) -> bytes:
    data = b"PK\x03\x04" + marker.encode("ascii")
    if size is not None:
        if size < len(data):
            raise ValueError("size smaller than the header")
        data = data + b"." * (size - len(data))
    return data


class DeviceSimulator:
    """The firmware's event drain, as documented and as the source does it.

    Mirrors crosspoint-reader src/util/PluginEvents.cpp (deliverLine/drain on
    the develop branch) and the download path in PluginHttp.cpp:

    * the manifest's download handler is read from device.json;
    * templates substitute {token}, {cfg.*}, {event.ts}, {event.id}, {event.*}
      values inserted as they are (drainSubstituted);
    * the URL is percent-encoded for spaces/control/non-ASCII only (escapeUrl);
    * the response streams to <dest>.part and is swapped in only on a clean 2xx
      with a complete body; otherwise the .part is removed and the line stays;
    * a download to a library extension marks the Library index dirty, and the
      Library walk skips zero-length files (LibraryBuilder.cpp).

    The simulated SD card is a directory. Like the real SDCard.openFileForWrite
    (SdFat open with O_CREAT, no mkdir), writing into a missing folder fails.
    """

    MAX_LINES_PER_DRAIN = 4
    LIBRARY_EXTENSIONS = (".epub", ".txt", ".md", ".xtc")

    def __init__(self, sd_root: Path, device_json: Path = DEVICE_JSON, config: dict | None = None):
        self.sd = sd_root
        self.manifest = json.loads(device_json.read_text(encoding="utf-8"))
        self.plugin_dir = sd_root / ".crosspoint" / "plugins" / device_json.parent.name
        self.config = dict(config or {})
        self.outbox = self.plugin_dir / "events.jsonl"
        self.seq = 0
        self.library_dirty = False
        self.fail_next_commit = False  # inject an SD rename failure once
        self.requests: list[dict] = []

    # -- events ------------------------------------------------------------
    def queue_event(self, event: str, vars: dict | None = None, ts: int = 1734212345,
                    event_id: str | None = None) -> str:
        """Emit like PluginEvents::emit: one JSON line, id = nonce-counter."""
        self.seq += 1
        event_id = event_id or f"3fa9c21b-{self.seq}"
        line = {"e": event, "id": event_id, "ts": ts, "vars": {k: str(v) for k, v in (vars or {}).items()}}
        self.outbox.parent.mkdir(parents=True, exist_ok=True)
        with self.outbox.open("a", encoding="utf-8") as fh:
            fh.write(json.dumps(line, separators=(",", ":")) + "\n")
        return event_id

    def queued_lines(self) -> list[dict]:
        if not self.outbox.exists():
            return []
        return [json.loads(l) for l in self.outbox.read_text(encoding="utf-8").splitlines() if l.strip()]

    # -- templating --------------------------------------------------------
    def substitute(self, template: str, event: dict) -> str:
        out = template
        for old, new in [("{token}", ""), *((f"{{cfg.{k}}}", str(v)) for k, v in self.config.items()),
                         ("{event.ts}", str(event.get("ts", 0))), ("{event.id}", event.get("id", ""))]:
            out = out.replace(old, new)
        for k, v in event.get("vars", {}).items():
            out = out.replace("{event." + k + "}", str(v))
        return out

    @staticmethod
    def escape_url(url: str) -> str:
        """Percent-encode spaces, control characters and non-ASCII; keep &?#/+=."""
        return "".join(c if (ord(c) > 32 and ord(c) < 127) or c in "+" else
                       "".join(f"%{b:02X}" for b in c.encode("utf-8")) for c in url)

    @staticmethod
    def is_plugin_path(p: str) -> bool:
        # protectedpaths::isPluginPath: absolute, no "..", not a credential store
        return len(p) > 1 and p[0] == "/" and ".." not in p and not re.search(
            r"(?i)/(wifi|opds|koreader)\.json$", p)

    def handler(self, event: str) -> dict | None:
        return self.manifest.get("events", {}).get(event)

    def build_request(self, event: dict):
        """The exact request the device would make for one queued line."""
        h = self.handler(event["e"])
        if h is None or "download" not in h:
            return None
        dl = h["download"]
        url = self.escape_url(self.substitute(dl["url"], event))
        headers = {k: self.substitute(v, event) for k, v in dl.get("headers", {}).items()}
        headers["User-Agent"] = "CrossPoint"
        dest = self.substitute(dl["dest"], event)
        return {"method": dl.get("method", "GET"), "url": url, "headers": headers, "dest": dest}

    # -- delivery ----------------------------------------------------------
    def _sd_open_for_write(self, path: Path):
        """Storage.openFileForWrite: O_CREAT without mkdir, so the parent must exist."""
        if not path.parent.is_dir():
            return None
        return path.open("wb")

    def deliver_line(self, event: dict, abort_after: int | None = None) -> bool:
        """True when the line counts as delivered (and is removed)."""
        h = self.handler(event["e"])
        if h is None:
            return True  # no handler anymore: counts as delivered
        req = self.build_request(event)
        if req is None:
            return True
        self.requests.append(req)
        if not self.is_plugin_path(req["dest"]):
            return True  # unsafe dest: delivered, retrying cannot fix the manifest
        dest = self.sd / req["dest"].lstrip("/")
        tmp = Path(str(dest) + ".part")
        fh = self._sd_open_for_write(tmp)
        if fh is None:
            print(f"[PHTP] Failed to open file for writing: {req['dest']}")
            return False  # -1: stays queued
        status, complete = -1, False
        try:
            parts = urlsplit(req["url"])
            conn = http.client.HTTPConnection(parts.hostname, parts.port, timeout=15)
            conn.request(req["method"], parts.path + ("?" + parts.query if parts.query else ""),
                         headers=req["headers"])
            resp = conn.getresponse()
            status = resp.status
            received = 0
            while True:
                chunk = resp.read(64 * 1024)
                if not chunk:
                    complete = True
                    break
                received += len(chunk)
                if abort_after is not None and received > abort_after:
                    conn.close()
                    raise ConnectionError("cancelled")
                if received > 1024 * 1024:
                    complete = False
                    break
                fh.write(chunk)
            conn.close()
        except (ConnectionError, OSError) as exc:
            print(f"[PHTP] API request (to file) failed: {type(exc).__name__}")
            complete = False
        finally:
            fh.close()
        if status < 0 or not complete:
            tmp.unlink(missing_ok=True)
            return False
        if not (200 <= status < 300):
            tmp.unlink(missing_ok=True)
            return False  # failed delivery: line stays queued
        if self.fail_next_commit:
            self.fail_next_commit = False
            tmp.unlink(missing_ok=True)
            return False  # SD rename failed: -1, stays queued
        # swap in: .part -> dest (with the .bak dance the firmware does)
        bak = Path(str(dest) + ".bak")
        bak.unlink(missing_ok=True)
        had_dest = dest.exists()
        if had_dest:
            dest.rename(bak)
        tmp.rename(dest)
        if had_dest:
            bak.unlink(missing_ok=True)
        if dest.suffix.lower() in self.LIBRARY_EXTENSIONS and not any(
                part.startswith(".") for part in dest.relative_to(self.sd).parts):
            self.library_dirty = True
        return True

    def drain(self):
        """pluginevents::drain: in order, stop at the first failure, max 4 lines."""
        lines = self.queued_lines()
        delivered, stalled = 0, False
        for line in lines:
            if delivered >= self.MAX_LINES_PER_DRAIN:
                break
            if self.deliver_line(line):
                delivered += 1
            else:
                stalled = True
                break
        remaining = lines[delivered:]
        if remaining:
            self.outbox.write_text("".join(json.dumps(l, separators=(",", ":")) + "\n" for l in remaining),
                                   encoding="utf-8")
        elif self.outbox.exists():
            self.outbox.unlink()
        return {"delivered": delivered, "stalled": stalled, "remaining": len(remaining)}

    # -- what the Library would show --------------------------------------
    def library_listing(self) -> list[str]:
        """Files the Library index lists under /Books (zero-length files skipped)."""
        books = self.sd / "Books"
        if not books.is_dir():
            return []
        listed = []
        for p in sorted(books.rglob("*")):
            if not p.is_file() or any(part.startswith(".") for part in p.relative_to(books).parts):
                continue
            if p.suffix.lower() not in self.LIBRARY_EXTENSIONS:
                continue
            if p.stat().st_size == 0:
                continue  # LibraryBuilder.cpp: "A zero-length book is a dangling directory entry"
            listed.append(str(p.relative_to(self.sd)))
        return listed
