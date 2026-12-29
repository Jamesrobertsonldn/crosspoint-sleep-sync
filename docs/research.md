# Research: the CrossPoint plugin event system, from primary sources

Written 2026-12-30. Every claim below is tied to a source that was read
directly: the firmware source (crosspoint-reader, develop branch, local
clone), the firmware's own docs, or a shipping plugin's `device.json`
fetched from the official hub catalogue. Where the three disagree, the
firmware source wins — it is what actually runs on the reader.

## Why this design is possible at all

CrossPoint has no background sync, no wake timer and no scheduled jobs —
verified by searching the firmware source for timer-wakeup and scheduler
code (none exists). What it does have is a plugin **event system**: a
plugin declares handlers in `device.json`, the firmware queues events as
they happen, and a *drain* delivers them when the device is online — or,
for opted-in handlers, by bringing Wi-Fi up at **sleep entry**. One
handler action is `download`: stream a URL to a file on the SD card.
That is the entire mechanism this project builds on.

## The schema, as the parser reads it

Source: `src/util/PluginEvents.cpp` (`refreshSubscriptions()`,
`loadPlugin()`) and `src/util/PluginHttp.cpp` (`readRequest()`), develop
branch, crosspoint-reader clone at `a4db019`.

| Key | Where | Type | Notes from the source |
|---|---|---|---|
| `title` | device.json | string | Display name. |
| `description` | device.json | string | Display text. |
| `config.file` | device.json | string | Plugin config filename, read from the plugin dir. |
| `auth` | device.json | object | Optional token-mint request (`auth.request`), retried after a 401/403. Not used by this project. |
| `events` | device.json | object | Map of event name → handler. One handler per event per plugin. |
| `events.<name>.request` | handler | object | `{url, method (default POST), headers, body}`. Response is an acknowledgement; body discarded (8 KB cap). |
| `events.<name>.download` | handler | object | `{url, method (default GET), headers, dest}`. Response streams to `dest` on SD, 1 MB cap, never buffered in RAM. |
| `events.<name>.toast` | handler | string | Popup template shown after success when a screen is available. |
| `events.<name>.require_meta` | handler | string | Only queue this handler's event when the book's metadata sidecar holds a non-empty value under this key. |
| `events.<name>.connect` | handler | bool | Opt into Wi-Fi bring-up at sleep entry. **Subscribing to `sleep.enter` implies it** (PluginEvents.cpp: subscribing sets the connect bit for that event). |

Templates substitute in `url`, `headers`, `body`, `dest` and `toast`
(docs/plugin-events.md, "Templates" section): `{cfg.<key>}` from the
plugin's config file, `{token}`, `{event.id}`, `{event.ts}` and per-event
fields (`{event.book}`, `{event.percent}`, `{event.end_percent}`, …).
`{event.id}` never repeats across queued events or reboots — it is the
dedupe key this project's server is built around.

Delivery semantics (PluginEvents.cpp + docs/plugin-events.md):

- **At-least-once, in order.** A failed delivery stays queued and is
  retried on a later drain. Servers must dedupe by `{event.id}`.
- **Sleep-entry drain budget:** 4 caller HTTP operations and a ~15 s
  cooperative window, shared across plugins, after joining Wi-Fi.
  Bring-up requires battery ≥ 20% and a saved network in range.
- A download to a library extension (`.epub`, `.txt`, `.md`, `.xtc`)
  marks the Library index stale; the book appears at next Library open.
  Zero-length files are skipped by the Library walk.
- A download streams to a `.part` file and is swapped into place only on
  a clean, complete 2xx — a cancelled transfer never replaces an
  existing file.
- **204 counts as delivered.** This is why the queue server answers 204
  on an empty queue: a 404 would be a *failed* delivery, leaving the
  event line in the outbox to burn budget on every future drain. The
  204 leaves a zero-length file at `dest`, which the Library skips.

## Two shipping plugins, compared

Fetched from the official hub catalogue
(`crosspoint-reader/crosspoint-plugin-hub`, catalog.json `base` URLs):

**kosync-autopush** (pklejch, v0.0.1) — the closest relative: binds
`reader.session` with `"connect": true` and a `request` handler (PUT
with `{cfg.*}` credentials in headers, `{event.*}` fields in the body,
plus a `toast`). Confirms the connect-opt-in pattern and header-based
auth in production. It only *pushes*; it never downloads.

**monthwallpaper** (marczykm, v2.0.2) — binds `sleep.enter` with a
`download` handler to a fixed dest (`/sleep.bmp`) plus a `toast`:
exactly this project's shape, with a fixed dest because it overwrites
one wallpaper. Sleep Sync needs a *unique* dest per delivery
(`/Books/Sync/{event.id}.epub`) because books accumulate — template
substitution in `dest` is documented and is what makes that possible.
Its device.json also carries top-level `author`/`version` keys: the
parser ignores unknown keys; they exist for the hub catalogue. Sleep
Sync keeps its version in `manifest.json` instead.

## Where this project's assumptions were checked

- *One handler per event per plugin* — so one download per sleep from
  this plugin. A second handler (e.g. `reader.exit` with
  `"connect": true`) would drain on the same sleep and could pull a
  second book; deferred — the 4-operation budget is shared with every
  other plugin (kosync-autopush included), and one book per sleep is
  the polite default. Revisit if the backlog ever matters.
- *Dest folder must exist.* The firmware opens the dest with SdFat
  `O_CREAT` and does not create folders (mirrored in the test suite's
  DeviceSimulator). The plugin README therefore makes creating
  `/Books/Sync/` install step 1.
- *The 1 MB cap is on the response*, so the server gates at enqueue
  time (default 1,000,000 bytes — deliberately just under any
  1 MiB reading of "1 MB") and again before serving.
- *Version caveat:* the parser behaviour above is develop-branch.
  The shipped reader firmware for the EEGOREAD A4 is CrossPoint
  2.1.0; the event surface must be confirmed on the device on arrival
  day (see README, "Hardware test protocol"). Everything server-side
  and everything simulatable is tested now; nothing in this document
  claims on-device verification that has not happened.
