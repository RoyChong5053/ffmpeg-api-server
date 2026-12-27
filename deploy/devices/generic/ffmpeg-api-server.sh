#!/usr/bin/env bash
# ffmpeg-api-server worker under modeldeck (custom /v1/ffmpeg endpoint).
# Generic across the fleet (LOQ / m64 / d3180 x86_64 Linux, Termux aarch64):
# resolves the repo from $HOME. Per-device tuning via entry env vars:
#   FFMPEG_WORKER_THREADS  encoder thread cap (default min(nproc,8))
#   FFMPEG_WORKER_NICE     run worker under `nice -n N` (weak/shared hosts)
set -euo pipefail
ROOT="${HOME:-/data/data/com.termux/files/home}"
cd "$ROOT/app/ffmpeg-api-server"
export PYTHONUNBUFFERED=1
export FFMPEG_WORKER_HOST=127.0.0.1
export FFMPEG_WORKER_PORT=11450
if [ -n "${FFMPEG_WORKER_NICE:-}" ]; then
  exec nice -n "$FFMPEG_WORKER_NICE" python3 worker/ffmpeg_worker.py "$@"
fi
exec python3 worker/ffmpeg_worker.py "$@"
