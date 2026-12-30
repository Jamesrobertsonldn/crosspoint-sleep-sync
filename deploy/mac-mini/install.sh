#!/bin/bash
# Install the Sleep Sync queue server on the Mac mini (idempotent).
#
#   deploy/mac-mini/install.sh [--load]
#
# Installs the Go server binary into ~/.local/share/sleep-sync (built
# from server/ with `go build` when a prebuilt binary is not already
# there), creates the data dir at ~/Library/Application
# Support/SleepSync, generates the shared token on first run (kept at
# <data dir>/token, mode 600, never in this repo), and writes the
# launchd user agent. With --load it also bootstraps the agent;
# without it, the agent starts at next login. The token is never
# printed; transfer it directly from the protected token file to
# the reader's config.json after verifying private HTTPS.
set -euo pipefail
umask 077

REPO_ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
INSTALL_DIR="$HOME/.local/share/sleep-sync"
DATA_DIR="$HOME/Library/Application Support/SleepSync"
PLIST="$HOME/Library/LaunchAgents/studio.jamesrobertson.sleep-sync.plist"
BINARY="$INSTALL_DIR/sleep-sync-server"

mkdir -p "$INSTALL_DIR" "$DATA_DIR" "$(dirname "$PLIST")"
chmod 700 "$INSTALL_DIR" "$DATA_DIR"

if [ -x "$REPO_ROOT/server/sleep-sync-server" ]; then
  cp "$REPO_ROOT/server/sleep-sync-server" "$BINARY"
  echo "installed prebuilt server binary"
elif command -v go >/dev/null 2>&1; then
  (cd "$REPO_ROOT/server" && go build -o "$BINARY" .)
  echo "built server binary with go"
else
  echo "error: no prebuilt server/sleep-sync-server and no go toolchain to build one" >&2
  exit 1
fi

if [ ! -s "$DATA_DIR/token" ]; then
  "$BINARY" gen-token > "$DATA_DIR/token"
  echo "generated a new shared token at $DATA_DIR/token"
fi
chmod 600 "$DATA_DIR/token"

sed -e "s|__SERVER__|$BINARY|g" \
    -e "s|__DATA_DIR__|$DATA_DIR|g" \
    "$REPO_ROOT/deploy/mac-mini/studio.jamesrobertson.sleep-sync.plist.template" > "$PLIST"
chmod 600 "$PLIST"
echo "wrote $PLIST"

if [ "${1:-}" = "--load" ]; then
  launchctl bootout "gui/$(id -u)/studio.jamesrobertson.sleep-sync" 2>/dev/null || true
  launchctl bootstrap "gui/$(id -u)" "$PLIST"
  echo "agent loaded"
fi

echo
echo "Queue data dir : $DATA_DIR"
echo "Loopback URL   : http://127.0.0.1:8788 (local only)"
echo "Reader URL     : use verified private HTTPS; see docs/deployment.md"
echo "Token file     : $DATA_DIR/token (mode 600; value not displayed)"
echo "Transfer the token directly to the reader configuration; never paste it into logs or messages."
