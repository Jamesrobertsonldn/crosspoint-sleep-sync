#!/bin/bash
# Install the Sleep Sync queue server on the Mac mini (idempotent).
#
#   deploy/mac-mini/install.sh [--load]
#
# Copies the server into ~/.local/share/sleep-sync, creates the data
# dir at ~/Library/Application Support/SleepSync, generates the shared
# token on first run (kept at <data dir>/token, mode 600, never in this
# repo), and writes the launchd user agent. With --load it also
# bootstraps the agent; without it, the agent starts at next login.
# The token is printed ONCE at the end: it goes into the plugin's
# config.json on the reader's SD card.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
INSTALL_DIR="$HOME/.local/share/sleep-sync"
DATA_DIR="$HOME/Library/Application Support/SleepSync"
PLIST="$HOME/Library/LaunchAgents/studio.jamesrobertson.sleep-sync.plist"
PYTHON3="$(command -v python3)"

mkdir -p "$INSTALL_DIR" "$DATA_DIR" "$(dirname "$PLIST")"
cp "$REPO_ROOT/server/sleep_sync_queue.py" "$INSTALL_DIR/sleep_sync_queue.py"

if [ ! -s "$DATA_DIR/token" ]; then
  "$PYTHON3" "$INSTALL_DIR/sleep_sync_queue.py" gen-token > "$DATA_DIR/token"
  chmod 600 "$DATA_DIR/token"
  echo "generated a new shared token at $DATA_DIR/token"
fi

sed -e "s|__PYTHON3__|$PYTHON3|g" \
    -e "s|__SERVER__|$INSTALL_DIR/sleep_sync_queue.py|g" \
    -e "s|__DATA_DIR__|$DATA_DIR|g" \
    "$REPO_ROOT/deploy/mac-mini/studio.jamesrobertson.sleep-sync.plist.template" > "$PLIST"
echo "wrote $PLIST"

if [ "${1:-}" = "--load" ]; then
  launchctl bootout "gui/$(id -u)/studio.jamesrobertson.sleep-sync" 2>/dev/null || true
  launchctl bootstrap "gui/$(id -u)" "$PLIST"
  echo "agent loaded"
fi

echo
echo "Queue data dir : $DATA_DIR"
echo "Server URL     : http://<this Mac's LAN or tailnet address>:8788"
echo "Shared token   : $(cat "$DATA_DIR/token")"
echo "Put that token in the Sleep Sync plugin's config.json on the SD card."
