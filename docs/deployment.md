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
(`<data dir>/token`, mode 600) and prints it once — it goes into the
plugin's `config.json` on the reader's SD card, together with the
server URL (`http://<mini LAN address>:8788`; the tailnet address
works too). The server binds 0.0.0.0 on the mini: reachable on the
home LAN and the tailnet, guarded by the token, and it must never be
port-forwarded or exposed publicly.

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

First books run enqueues nothing (it primes the high-water mark);
add `--backfill N` once if the N most recent books should go over
immediately. `--dry-run` prints the plan and changes nothing.

## Calibre OPDS on the home LAN (one-time fix)

Today the mini's Calibre content server listens on loopback only, so
the reader cannot browse the library over home Wi-Fi (the push routes
— Calibre Wireless via the CrossPoint plugin — are unaffected). Fix:
change the calibre-server launch arguments from `--listen-on
127.0.0.1` to the LAN interface (or 0.0.0.0), keep Calibre's user
authentication enabled for the content server, and do not enable
local write access from the LAN. Verify from a *different* device on
the LAN (not loopback): `http://<mini LAN address>:8080/opds` should
answer and require the Calibre credentials. Any existing Tailscale Serve route to the same Calibre
(`https://<mac-name>.<tailnet-name>.ts.net/calibre`) is separate
and stays untouched. Never expose the content server
publicly.

## Token rotation

```sh
launchctl bootout gui/$(id -u)/studio.jamesrobertson.sleep-sync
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
