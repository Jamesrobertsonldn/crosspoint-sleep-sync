# AGENTS.md — working in this repo

CrossPoint Sleep Sync: a declarative plugin + two Go binaries
(queue server and bridge) that deliver queued EPUBs to a CrossPoint
reader at sleep entry. Read `README.md` for the user view and
`docs/research.md` before touching the plugin — it records what the
firmware actually does, from its source.

## Layout

- `plugin/` — reader-side package. `device.json` IS the plugin.
- `server/` — the queue server + CLI (`serve`, `enqueue`, `list`,
  `gen-token`), in Go, stdlib only. (Was Python until 2026-12-30;
  ported for memory: ~8 MB RSS vs ~23 MB.)
- `bridge/` — the single enqueue bridge, in Go: one binary, three
  passes (news / new books / Readeck). Replaced the three Python
  bridges on 2026-12-30.
- `deploy/mac-mini/` — installer + launchd template.
- `docs/` — `research.md` (firmware ground truth), `deployment.md`
  (mini runbook).
- `tests/` — Python, dev-only: the `device.json` schema test and the
  DeviceSimulator integration tests, which build the Go server and
  drive it over HTTP. `tests/helpers.py` holds `make_epub` and the
  DeviceSimulator itself.

## Commands

```sh
cd server && go test ./... && go build -o sleep-sync-server .   # server suite + binary
cd bridge && go test ./...                                     # bridge suite, must be green
python3 -m unittest discover -s tests        # schema + device-simulator suites
server/sleep-sync-server serve --data-dir /tmp/ss --bind 127.0.0.1
server/sleep-sync-server enqueue --data-dir /tmp/ss book.epub
bridge/sleep-sync-bridge --library <lib> --data-dir /tmp/ss --watch-dir <dir> --dry-run
```

## Invariants — never regress these

1. **The reader side stays declarative.** `device.json` only; no
   on-device code paths. If a behaviour seems to need one, it is out
   of scope — say so instead of inventing it.
2. **Dependency-light.** The runtime is Go: the server is stdlib
   only, the plugin is declarative JSON — no exceptions. The bridge
   carries one dependency, the pure-Go SQLite driver
   (`modernc.org/sqlite`, pinned in `bridge/go.mod`), because Go's
   stdlib has no SQLite and it must read Calibre's database. No
   other dependency lands without a reason recorded here. Python
   survives only in `tests/` (the device simulator + schema test),
   which never ships to the reader or the mini.
3. **The 1 MB gate is the firmware's cap**, enforced at enqueue AND
   before serving. Default 1,000,000 bytes.
4. **Event-id dedupe is sacred.** Reservations are keyed by
   `{event.id}`; a replay re-serves the same file; only a completed
   response completes a reservation. Only *unserved* reservations
   take a filename out of the queue (a served file lives in
   `served/`; tomorrow's `news.epub` must not be blocked by
   yesterday's). A known event whose exact reserved bytes are unavailable
   must fail retryably, never be reassigned to the next book or report an
   empty queue.
5. **Empty queue = 204**, never 404. A 404 is a failed delivery in
   the firmware's eyes and retries forever.
6. **Unique dest per delivery** (`{event.id}` in the path). Nothing
   overwrites a book already on the reader.
7. **No credentials in the repo.** The shared token is generated at
   install time into the data dir (mode 600) or `SLEEP_SYNC_TOKEN`;
   config files in the repo carry placeholders only. The installer binds
   loopback and never prints the token; the reader uses an independently
   verified private HTTPS route.
8. **This repo is public.** Docs, examples and tests use placeholders
   only — never real hostnames, tailnet names, LAN IPs from an actual
   network, personal data, or real tokens. Fixture tokens must read
   as fixtures (`test-token-…`).
9. **The enqueue status strings are an API** (`queued` / `oversize` /
   `exists`): the CLI's exit code (0 / 2) and the bridge depend on
   them. A file routed to `oversize/` reports `oversize`, but any real
   error in the batch must dominate oversize and return 1 regardless of
   input order. Baseline all enabled bridge lanes with `--prime-only`
   before scheduled use; priming is not a delivery receipt.

## Changing device.json

The allowed keys are pinned by `tests/test_plugin_schema.py` from the
firmware parser (`src/util/PluginEvents.cpp`, develop). If the
firmware grows a key: update `docs/research.md`, the schema test and
the plugin in the same commit, and re-run the full suite.

## Verification

- All three suites green before every commit (`go test` in `server/`
  and `bridge/`, unittest in `tests/`), `go vet` clean; new behaviour
  lands with a test.
- The DeviceSimulator mirrors the firmware's drain semantics — if
  you change delivery behaviour, the simulator is the first thing to
  reconcile against `docs/research.md`.
- Nothing here is verified on hardware until the arrival-day protocol
  (README → Status) has run on a real reader. Never claim otherwise.
