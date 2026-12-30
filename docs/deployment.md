# Deployment: Mac mini + Calibre

The queue server and bridges run on a Mac mini, next to Calibre.
Everything below is also the runbook: install, checks, token rotation,
rollback. In the reference setup the mini-side work is done by a
local agent; this document is the contract it builds to.

## Layout on the mini

| Piece | Location |
|---|---|
| Server binary | `~/.local/share/sleep-sync/sleep-sync-server` (Go, built by the installer) |
| Data dir (queue/, served/, oversize/, state.json, token, server.log) | `~/Library/Application Support/SleepSync` |
| launchd agent | `~/Library/LaunchAgents/studio.jamesrobertson.sleep-sync.plist` |
| Bridge | `bridge/sleep-sync-bridge` (Go binary, built from this repo) |
| Calibre library | `~/Books/Calibre Library` |

## Install

```sh
deploy/mac-mini/install.sh          # add --load to start it now
```

Idempotent. The installer generates the shared token on first run
(`<data dir>/token`, mode 600) without displaying its value. The
server binds to loopback only. Use a verified TLS-terminating private
reverse proxy for the reader, preserving existing route mappings.
For a tailnet-enabled client, for example, use the HTTPS route on an
existing Tailscale Serve listener. Do not enable Funnel or public
port forwarding. A reader without tailnet access needs an independently
verified private home-LAN route with trusted TLS. Never send the shared
token over plain HTTP. Transfer it directly from the owner-only file
to the device configuration; never log or mail it.

Checks:

```sh
curl -s http://127.0.0.1:8788/health            # {"ok":true,"queued":n,...}
~/.local/share/sleep-sync/sleep-sync-server list \
    --data-dir ~/Library/Application\ Support/SleepSync
launchctl print gui/$(id -u)/studio.jamesrobertson.sleep-sync | head
```

## Bridge (scheduled on the mini)

One Go binary, three passes (news / new books / Readeck), one state
file (`<data dir>/bridge-state.json`). Build it on the mini
(`cd bridge && go build -o sleep-sync-bridge .`) or copy in a
prebuilt darwin/arm64 binary. It hands files to the server binary's enqueue
command (`--server-cli`), so the two Go binaries are all the mini needs.

Suggested cadence: hourly, plus one run at ~06:45 so the morning
news (Calibre fetches at 06:30) is queued before breakfast. One
mechanism (launchd StartCalendarInterval or an existing scheduler),
not both:

```sh
sleep-sync-bridge --library ~/Books/Calibre\ Library     --data-dir ~/Library/Application\ Support/SleepSync     --watch-dir <Readeck export folder>     --server-cli ~/.local/share/sleep-sync/sleep-sync-server
```

Before scheduling, do a dry run (`--dry-run` changes nothing). Then
run once with `--prime-only` for the enabled lanes to baseline existing
ordinary books, recent news and Readeck files without enqueuing them.
Repeat the dry run to verify zero backlog. A prime is not a delivery
receipt. Only enable the regular schedule after the test passes; add
`--backfill N` deliberately and separately if the user requests it.

## Calibre OPDS on the home LAN

Keep the existing loopback Calibre listener and existing private tailnet
HTTPS route intact. For a reader on home Wi-Fi, verify a separate
private authenticated HTTPS route that works with the device's DNS
and certificate validation. Do not open an all-interface plaintext
listener, share credentials in URLs, or grant local write access.
Verify OPDS from a different authorized device; the absence of an
actual reader test is a hold, not a successful pairing.

## Token rotation

```sh
launchctl bootout gui/$(id -u)/studio.jamesrobertson.sleep-sync
umask 077
~/.local/share/sleep-sync/sleep-sync-server gen-token \
  > ~/Library/Application\ Support/SleepSync/token
chmod 600 ~/Library/Application\ Support/SleepSync/token
launchctl bootstrap gui/$(id -u) \
  ~/Library/LaunchAgents/studio.jamesrobertson.sleep-sync.plist
```

Then update `config.json` on the SD card with the new token. The old
token stops working the moment the service restarts.

## Rollback

```sh
launchctl bootout gui/$(id -u)/studio.jamesrobertson.sleep-sync
rm ~/Library/LaunchAgents/studio.jamesrobertson.sleep-sync.plist
```

The data dir can stay (it is only a queue) or be deleted; the reader
keeps every book it already downloaded. Removing the plugin from the
SD card (`/.crosspoint/plugins/`) disables the device side completely.

## Arrival-day bindings (EEGOREAD A4)

1. Point the plugin's `config.json` at the mini (URL + token above);
   create `/Books/Sync/` on the SD card first — the firmware cannot.
2. Bind Calibre's Reading List "To Reader" queue to the real device
   (it is deliberately unbound until the A4 is identified).
3. Point kosync-autopush at the crosspoint-sync server on the mini.
4. Run the hardware test protocol in the README.


### Reliability and performance (second review)

- A reservation is committed atomically before a response begins. Unreadable,
  malformed or unsupported reservation state stops startup; retain the state
  and reconcile it instead of deleting it. A completed response first records
  the exact served filename and content digest; interrupted moves are recovered
  on the next request. If exact bytes cannot be proved, the request fails
  retryably without consuming the next queue item. Keep the queue, served files
  and state together in backups. Do not downgrade while a completion intent
  is present; older binaries cannot recover it.
- Enqueue publication cannot overwrite a concurrent producer’s file. The
  service owns a single data-directory process lock. The bridge owns a
  separate checkpoint lock, records successful lanes independently, and skips
  unchanged checkpoint writes. A later source failure will not undo an earlier
  completed lane. A crash inside a partially completed enqueue batch is still
  not a transactional multi-file receipt; retain the inputs and reconcile the
  queue before manual replay. No device delivery is proved by enqueue alone.
- Normal imports posted after baseline without an EPUB are retained as pending
  until the format is available, even when a newer book has advanced the
  watermark. Historical metadata is not re-enqueued. State checkpoints should
  accompany any rollback. Unreadable Readeck sources (as opposed to an absent
  optional export directory) fail explicitly.
- Directory scans cache file metadata for sorting and size checks. Already-seen
  ordinary Calibre rows are filtered before disk checks. Synthetic benchmarks
  on Apple M4 with 1,000 queued files and 10,000 old book rows measure those
  operations in isolation; they are not end-to-end transfer latency claims.
