#!/usr/bin/env bash
# ffmpeg-hub: batch image-compression orchestrator (M3).
# Go single binary + embedded UI, deployed on m64; LOQ accesses over LAN.
# Data dir: ~/.local/state/ffmpeg-hub (settings.json 0600 + jobs.json).
set -euo pipefail
ROOT="${HOME:-/home/roychong}"
HUB_DIR="$ROOT/app/ffmpeg-api-server/hub"
BIN="$ROOT/app/ffmpeg-api-server/hub/ffmpeg-hub"
DATA="$HOME/.local/state/ffmpeg-hub"

mkdir -p "$DATA"
cd "$HUB_DIR"

# build if missing or source newer
if [ ! -x "$BIN" ] || [ -n "$(find . -name '*.go' -newer "$BIN" -print -quit 2>/dev/null)" ] || \
   [ -n "$(find web -type f -newer "$BIN" -print -quit 2>/dev/null)" ]; then
  echo "[ffmpeg-hub] building..."
  CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$BIN" .
fi

exec "$BIN" -data "$DATA" "$@"
