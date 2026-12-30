# CrossPoint Sleep Sync

**Your e-reader picks up its new books by itself — every time you put it down.**

CrossPoint (the open-source firmware for Xteink-class e-readers) has no
background sync: no wake timer, no scheduled jobs, no push. Books move
when you open a transfer mode and send them. Sleep Sync closes that gap
with a mechanism the firmware already has — the plugin **event system**:

1. A tiny **queue server** runs on a computer at home (in our setup, a
   Mac mini next to Calibre). Anything new — the morning's news issues,
   books added to the library, saved articles — is placed in its queue
   by small **bridge** scripts.
2. A declarative **plugin** on the reader (a single `device.json`, no
   code) subscribes to the `sleep.enter` event with a *download*
   action. When you finish reading and the reader goes to sleep, the
   firmware joins your Wi-Fi, asks the server for the next queued EPUB,
   and saves it to the SD card.
3. Next time you open the Library, the book is simply there.

```
 Calibre news ──► news bridge ──┐
 Calibre books ─► calibre bridge ├─► queue server ──► reader (at sleep entry)
 Readeck ───────► readeck bridge ┘        ▲
                              one EPUB per sleep, oldest first
```

## Pieces

| Folder | What it is |
|---|---|
| `plugin/` | The reader-side plugin package: `device.json` (the whole plugin), `manifest.json`, a config example, and its own README with install steps. |
| `server/` | The queue server and enqueue CLI, written in Go (stdlib only, no dependencies): one static binary, ~8 MB resident. |
| `bridge/` | The single enqueue bridge, written in Go: one static binary running three passes (news, new Calibre books, Readeck exports), with `--dry-run` and `--prime-only` (baseline without enqueuing). |
| `deploy/mac-mini/` | Installer + launchd agent for running the server on a Mac mini. |
| `docs/research.md` | How the event system actually works, verified against the firmware source and two shipping plugins. |
| `docs/deployment.md` | The Mac mini + Calibre runbook. |
| `tests/` | The full test suite (see below). |

## How the delivery stays correct

The firmware's delivery is *at-least-once*: an interrupted download is
retried on a later drain under the **same event id**. The server is
built around that:

- Each request **reserves** the next file for its event id before
  streaming; a replay of the same id re-serves the same file, and only
  a completed response moves the file to `served/`.
- Files land on the reader under a **unique name per event**
  (`/Books/Sync/{event.id}.epub`), so nothing ever overwrites.
- An **empty queue answers 204**, which the firmware counts as
  delivered — a 404 would leave the event queued forever, burning the
  sleep-drain budget every night. The 204 leaves a zero-length file
  the Library walk skips.
- A shared **token** (generated at install, never committed) guards
  the server; use only a verified private HTTPS connection, never plaintext LAN
  or the public internet.

## Hard limits (by design of the firmware, not of this code)

- **1 MB per file.** The event-download cap. Oversize EPUBs are kept
  aside by the server and flagged for the Calibre Wireless route.
- **One book per sleep** from this plugin, within a per-drain budget
  (~4 HTTP operations, ~15 s) shared with every other plugin.
- **Sync happens at sleep entry**, not on a clock — a reader that
  sleeps in a drawer for a week syncs when you next read on it.
- The radio only comes up with **battery ≥ 20 %** and a saved network
  in range. Measured cost is on the order of half a milliamp-hour per
  sync: negligible against weeks of standby.

## Install (summary)

Server and bridge are both Go: `cd server && go build` and
`cd bridge && go build` (or take release binaries), install the
server with `deploy/mac-mini/install.sh` on the Mac, then dry-run and prime the enabled lanes before scheduling
the bridge — see `docs/deployment.md`. Nothing at runtime needs an
interpreter.

Reader: copy `plugin/` into the plugins folder on the SD card, create
`/Books/Sync/` (the firmware cannot create folders), and write
`config.json` next to `device.json` with your server URL and token —
`plugin/README.md` has the exact steps.

## Tests

```sh
python3 -m unittest discover -s tests
```

Three suites, all headless. Go server (`cd server && go test
./...`): queue ordering, the 1 MB gate at the real boundary,
reservation/replay semantics, token auth, empty-queue behaviour.
Go bridge (`cd bridge && go test ./...`): the three passes against a
fixture Calibre library, handing over to the real server binary.
Python (`python3 -m unittest discover -s tests`): a `device.json`
schema test whose allowed keys come from the firmware's own parser
source, and a **device simulator** — a replay of the firmware's
documented drain behaviour (templates, `.part` swap, outbox
semantics) — driving the real Go server binary over HTTP, including
a mid-download abort.

## Status

Software-complete and fully tested off-device (2026-12-30). The whole runtime — server and bridge — is Go: two static binaries, no interpreter, single-digit megabytes of resident memory for the always-on server (measured 7.6 MB RSS at idle). The event
surface is documented against CrossPoint's develop branch; the reader
it was built for runs CrossPoint 2.1.0, so the on-device confirmation
is an arrival-day job:

1. Install the plugin; put the reader to sleep with one book queued —
   it should be in the Library on wake.
2. Sleep again with an empty queue — one short request, nothing new.
3. Kill the Wi-Fi mid-drain once — the same book, not the next one,
   must arrive on the following sleep (the dedupe test, live).

## Licence

MIT for the code in this repository (see `LICENSE`). The plugin's
`device.json` is configuration for CrossPoint (MIT; its combined
binary is GPLv3 via wolfSSL) — this project is not affiliated with
CrossPoint or Xteink.
