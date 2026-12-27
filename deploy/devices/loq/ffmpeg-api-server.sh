#!/usr/bin/env bash
# ffmpeg-api-server worker under modeldeck (custom /v1/ffmpeg endpoint).
# LOQ: Ryzen 7 7435HS 16T — main ffmpeg compute node; per-task thread cap
# handled inside the worker (min(nproc, 8)); no nice (primary node).
set -euo pipefail
cd /home/roychong/app/ffmpeg-api-server
export PYTHONUNBUFFERED=1
export FFMPEG_WORKER_HOST=127.0.0.1
export FFMPEG_WORKER_PORT=11450
exec python3 worker/ffmpeg_worker.py "$@"
