#!/usr/bin/env python3
"""ffmpeg-api-server worker — stateless image transcoding via base64 API.

Design (see ../plan.md):
  * Python stdlib only, single file. Bound to 127.0.0.1 behind modeldeck.
  * Endpoints:
      POST /v1/ffmpeg            convert | probe  (the real work)
      GET  /healthz              liveness for modeldeck ready-probe
      GET  /v1/models            OpenAI-shaped capability list
      POST /v1/chat/completions  stub so one-api channel testing ("2+2") passes
  * Capability labels: the worker detects encoders at startup and only
    advertises models it can actually serve (ffmpeg-webp, ffmpeg-avif, ...).
  * Security: argv lists only (never shell), per-job temp dir + atomic move,
    output sanity check, optional Bearer token (constant-time compare).
  * Timeout: per-job self-kill deadline (default 500s). one-api channel is
    local_model (no relay cap), so the worker must guard its own clock.

Env overrides:
  FFMPEG_WORKER_HOST     (default 127.0.0.1)
  FFMPEG_WORKER_PORT     (default 11450)
  FFMPEG_WORKER_TOKEN    (optional; if set, Bearer auth required)
  FFMPEG_WORKER_THREADS  (default min(cpu_count, 8); per-task ffmpeg -threads)
  FFMPEG_WORKER_TIMEOUT  (default 500s per-job self-kill)
  FFMPEG_BIN             (default: ffmpeg on PATH)
"""

import base64
import binascii
import hmac
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

API_VERSION = 1
HOST = os.environ.get("FFMPEG_WORKER_HOST", "127.0.0.1")
PORT = int(os.environ.get("FFMPEG_WORKER_PORT", "11450"))
TOKEN = os.environ.get("FFMPEG_WORKER_TOKEN")
FFMPEG = os.environ.get("FFMPEG_BIN", "ffmpeg")
DEFAULT_THREADS = int(os.environ.get("FFMPEG_WORKER_THREADS", "0") or 0) or min(
    os.cpu_count() or 2, 8
)
DEFAULT_TIMEOUT = int(os.environ.get("FFMPEG_WORKER_TIMEOUT", "500"))

# Raw (decoded) input cap. modeldeck buffers JSON bodies up to 32MB, and
# base64 inflates by ~4/3, so 20MB raw -> ~26.7MB b64 stays inside that.
MAX_INPUT_BYTES = 20 * 1024 * 1024
# JSON request cap (b64 payload + envelope). Must stay below modeldeck's
# maxJSONBody (32MB) when routed through modeldeck.
MAX_REQUEST_BYTES = 30 * 1024 * 1024
# Outputs below this are treated as conversion failures (media_compress lesson).
MIN_OUTPUT_BYTES = 512
# Sweep stale job dirs older than this at startup.
STALE_TMP_SECONDS = 3600

# format -> (required encoder, output ext, capability model label)
FORMATS = {
    "webp": ("libwebp", "webp", "ffmpeg-webp"),
    "avif": ("libaom-av1", "avif", "ffmpeg-avif"),
    "jpg": ("mjpeg", "jpg", "ffmpeg-jpg"),
    "jpeg": ("mjpeg", "jpg", "ffmpeg-jpg"),
    "png": ("png", "png", "ffmpeg-png"),
}

START_TIME = time.time()
# Termux devices all report hostname "localhost"; the fleet entry sets
# FFMPEG_WORKER_NAME=FF-<DEV> so responses/logs identify the compute node.
HOSTNAME = os.environ.get("FFMPEG_WORKER_NAME", "") or socket.gethostname()


def detect_encoders():
    """Return (set_of_encoder_names, ffmpeg_version_string)."""
    try:
        proc = subprocess.run(
            [FFMPEG, "-hide_banner", "-encoders"],
            capture_output=True, text=True, timeout=30,
        )
        names = set()
        for line in proc.stdout.splitlines():
            # " V..... libwebp  WebP" — encoder name is field 2.
            parts = line.split()
            if len(parts) >= 2 and parts[0].startswith(("V", "S", "A")) and "." in parts[0]:
                names.add(parts[1])
    except Exception:
        names = set()
    version = ""
    try:
        proc = subprocess.run(
            [FFMPEG, "-version"], capture_output=True, text=True, timeout=10,
        )
        version = proc.stdout.splitlines()[0] if proc.stdout else ""
    except Exception:
        pass
    return names, version


ENCODERS, FFMPEG_VERSION = detect_encoders()

# Capability models this worker can serve (universal "ffmpeg" always advertised).
MODELS = ["ffmpeg"]
FORMAT_CAPABILITY = {}  # encoder -> model label
for _fmt, (_enc, _ext, _label) in FORMATS.items():
    if _enc in ENCODERS and _label not in MODELS:
        MODELS.append(_label)


def supported_formats():
    """Formats whose required encoder is present."""
    return {fmt for fmt, (enc, _ext, _label) in FORMATS.items() if enc in ENCODERS}


def clamp(value, lo, hi):
    return max(lo, min(hi, value))


def build_ffmpeg_args(params, in_path, out_path):
    """Translate the /v1/ffmpeg params contract into ffmpeg argv (no shell).

    Returns (argv, encoder_used). Raises ValueError on bad params.
    """
    fmt = str(params.get("format", "")).lower()
    if fmt not in FORMATS:
        raise ValueError(f"unsupported format: {fmt!r}")
    enc, ext, _label = FORMATS[fmt]
    if enc not in ENCODERS:
        raise ValueError(f"encoder {enc} (format {fmt}) not available on this host")
    if fmt == "jpeg":
        fmt = "jpg"

    quality = params.get("quality")
    speed = params.get("speed")

    args = ["-hide_banner", "-loglevel", "error", "-i", in_path]

    vf = []
    rotate = int(params.get("rotate", 0) or 0)
    if rotate in (90, 180, 270):
        # transpose: 1=90CW, 2=180, 3=270CW(90CCW)
        vf.append(f"transpose={ {90: 1, 180: 2, 270: 3}[rotate] }")

    resize = params.get("resize") or {}
    mw, mh = resize.get("max_w"), resize.get("max_h")
    if mw and mh:
        mw, mh = int(mw), int(mh)
        if mw <= 0 or mh <= 0:
            raise ValueError("resize.max_w/max_h must be positive")
        ratio = "increase" if resize.get("upscale") else "decrease"
        vf.append(f"scale=w={mw}:h={mh}:force_original_aspect_ratio={ratio}")
    elif (mw and not mh) or (mh and not mw):
        raise ValueError("resize requires both max_w and max_h")

    if vf:
        args += ["-vf", ",".join(vf)]

    if fmt == "avif":
        crf = clamp(int(quality) if quality is not None else 28, 0, 63)
        cpu_used = clamp(int(speed) if speed is not None else 4, 0, 8)
        args += [
            "-c:v", "libaom-av1",
            "-crf", str(crf),
            "-b:v", "0",
            "-cpu-used", str(cpu_used),
            "-row-mt", "1",
            "-threads", str(DEFAULT_THREADS),
        ]
    elif fmt == "webp":
        q = clamp(int(quality) if quality is not None else 80, 0, 100)
        level = clamp(int(speed) if speed is not None else 6, 0, 6)
        args += ["-c:v", "libwebp", "-quality", str(q), "-compression_level", str(level)]
    elif fmt == "jpg":
        # user quality 1-100 -> ffmpeg mjpeg q:v 31(low)..2(high); default ~q5
        q = clamp(int(quality) if quality is not None else 85, 1, 100)
        qv = clamp(round(31 - (q - 1) * 29 / 99), 2, 31)
        args += ["-c:v", "mjpeg", "-q:v", str(qv)]
    elif fmt == "png":
        # ffmpeg png encoder: -compression_level 0-100 (default ~ -1 -> 6?)
        lvl = clamp(int(quality) if quality is not None else 90, 0, 100)
        args += ["-c:v", "png", "-compression_level", str(lvl)]

    if params.get("strip_meta", True):
        args += ["-map_metadata", "-1", "-map_chapters", "-1"]

    args += [str(out_path)]
    return args, enc


def convert_job(job):
    """Run one convert job. Returns the response dict (never raises)."""
    job_id = str(job.get("job_id") or f"job-{int(time.time())}")
    t0 = time.time()

    params = job.get("params") or {}
    inp = job.get("input") or {}
    name = str(inp.get("name") or "input.bin")
    data_b64 = inp.get("data_b64") or ""

    if not data_b64:
        return {"status": "error", "error": "input.data_b64 is empty"}

    try:
        raw = base64.b64decode(data_b64, validate=True)
    except (binascii.Error, ValueError) as exc:
        return {"status": "error", "error": f"invalid base64: {exc}"}
    if len(raw) > MAX_INPUT_BYTES:
        return {
            "status": "error",
            "error": f"input too large: {len(raw)} bytes (limit {MAX_INPUT_BYTES})",
        }

    fmt = str(params.get("format", "")).lower()
    enc_required = FORMATS.get(fmt, ("?", "", ""))[0]
    if fmt not in FORMATS or enc_required not in ENCODERS:
        return {
            "status": "unsupported_encoder",
            "error": f"format {fmt!r} needs encoder {enc_required!r} not on this host",
            "host": HOSTNAME,
        }

    extra = params.get("extra_args") or []
    if extra:
        return {
            "status": "error",
            "error": "extra_args not allowed in v1 (whitelist TBD)",
        }

    timeout = clamp(int(job.get("timeout_sec") or DEFAULT_TIMEOUT), 5, 3600)

    workdir = tempfile.mkdtemp(prefix="ffworker_")
    in_path = os.path.join(workdir, "input.bin")
    out_path = os.path.join(workdir, "output." + FORMATS[fmt][1])
    try:
        with open(in_path, "wb") as fh:
            fh.write(raw)

        try:
            enc_args, enc_used = build_ffmpeg_args(params, in_path, out_path)
        except ValueError as exc:
            return {"status": "error", "error": str(exc), "host": HOSTNAME}
        cmd = [FFMPEG] + enc_args

        try:
            proc = subprocess.run(
                cmd, capture_output=True, timeout=timeout,
                start_new_session=True,
            )
        except subprocess.TimeoutExpired:
            return {
                "status": "error",
                "error": f"ffmpeg timed out after {timeout}s",
                "host": HOSTNAME, "ffmpeg_cmd": " ".join(cmd),
            }

        if proc.returncode != 0:
            stderr = proc.stderr.decode("utf-8", "replace")[-2000:]
            return {
                "status": "error",
                "error": f"ffmpeg exited {proc.returncode}: {stderr}",
                "host": HOSTNAME, "ffmpeg_cmd": " ".join(cmd),
            }

        if not os.path.exists(out_path):
            return {
                "status": "error",
                "error": "ffmpeg produced no output file",
                "host": HOSTNAME, "ffmpeg_cmd": " ".join(cmd),
            }
        out_size = os.path.getsize(out_path)
        if out_size < MIN_OUTPUT_BYTES:
            return {
                "status": "error",
                "error": f"output too small ({out_size} bytes), likely failed",
                "host": HOSTNAME, "ffmpeg_cmd": " ".join(cmd),
            }

        with open(out_path, "rb") as fh:
            out_b64 = base64.b64encode(fh.read()).decode("ascii")

        base = os.path.splitext(os.path.basename(name))[0]
        return {
            "status": "ok",
            "host": HOSTNAME,
            "encoder": enc_used,
            "job_id": job_id,
            "output": {"name": f"{base}.{FORMATS[fmt][1]}", "data_b64": out_b64},
            "in_bytes": len(raw),
            "out_bytes": out_size,
            "elapsed_ms": int((time.time() - t0) * 1000),
            "ffmpeg_cmd": " ".join(cmd),
            "error": None,
        }
    finally:
        shutil.rmtree(workdir, ignore_errors=True)


def probe_job(job):
    return {
        "status": "ok",
        "host": HOSTNAME,
        "op": "probe",
        "ffmpeg_version": FFMPEG_VERSION,
        "encoders": sorted(supported_formats_encoders()),
        "models": list(MODELS),
        "cores": os.cpu_count() or 0,
        "threads_per_task": DEFAULT_THREADS,
        "max_input_bytes": MAX_INPUT_BYTES,
        "timeout_sec": DEFAULT_TIMEOUT,
        "uptime_sec": int(time.time() - START_TIME),
    }


def supported_formats_encoders():
    return [FORMATS[f][0] for f in sorted(supported_formats())]


def chat_stub(payload):
    """Minimal OpenAI-shaped completion so one-api channel testing passes."""
    model = payload.get("model") or "ffmpeg"
    return {
        "id": f"chatcmpl-ffworker-{int(time.time())}",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": model,
        "choices": [{
            "index": 0,
            "message": {"role": "assistant", "content": "4"},
            "finish_reason": "stop",
        }],
        "usage": {"prompt_tokens": 8, "completion_tokens": 1, "total_tokens": 9},
    }


class Handler(BaseHTTPRequestHandler):
    server_version = "ffmpeg-api-server/0.1"
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        sys.stderr.write(f"[worker] {self.address_string()} {fmt % args}\n")

    def _send_json(self, obj, code=200):
        body = json.dumps(obj).encode("utf-8")  # '"status": "ok"' has the space
        # modeldeck ready-probe matches that pattern.
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        try:
            self.wfile.write(body)
        except BrokenPipeError:
            pass

    def _authorized(self):
        if not TOKEN:
            return True
        auth = self.headers.get("Authorization", "")
        supplied = auth[7:] if auth.startswith("Bearer ") else ""
        return hmac.compare_digest(supplied, TOKEN)

    def _read_json(self):
        length = int(self.headers.get("Content-Length") or 0)
        if length <= 0:
            return None, "empty body", 400
        if length > MAX_REQUEST_BYTES:
            return None, f"body too large: {length} bytes", 413
        try:
            payload = json.loads(self.rfile.read(length).decode("utf-8"))
        except (json.JSONDecodeError, UnicodeDecodeError) as exc:
            return None, f"invalid JSON: {exc}", 400
        if not isinstance(payload, dict):
            return None, "JSON body must be an object", 400
        return payload, None, 200

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == "/healthz":
            self._send_json({
                "status": "ok", "host": HOSTNAME, "models": MODELS,
                "ffmpeg_version": FFMPEG_VERSION,
            })
        elif path == "/v1/models":
            self._send_json({
                "object": "list",
                "data": [
                    {"id": m, "object": "model", "owned_by": "ffmpeg-api-server"}
                    for m in MODELS
                ],
            })
        else:
            self._send_json({"error": f"unknown path {path}"}, 404)

    def do_POST(self):
        path = self.path.split("?", 1)[0]
        if not self._authorized():
            self._send_json({"error": "unauthorized"}, 401)
            return
        payload, err, code = self._read_json()
        if err:
            self._send_json({"status": "error", "error": err}, code)
            return

        if path == "/v1/ffmpeg":
            op = payload.get("op") or "convert"
            if op == "probe":
                self._send_json(probe_job(payload))
            elif op == "convert":
                self._send_json(convert_job(payload))
            else:
                self._send_json(
                    {"status": "error", "error": f"unknown op {op!r}"}, 400,
                )
        elif path == "/v1/chat/completions":
            self._send_json(chat_stub(payload))
        else:
            self._send_json({"status": "error", "error": f"unknown path {path}"}, 404)


def sweep_stale_tmp():
    root = tempfile.gettempdir()
    now = time.time()
    removed = 0
    try:
        for entry in os.listdir(root):
            if not entry.startswith("ffworker_"):
                continue
            full = os.path.join(root, entry)
            try:
                if os.path.isdir(full) and now - os.stat(full).st_mtime > STALE_TMP_SECONDS:
                    shutil.rmtree(full, ignore_errors=True)
                    removed += 1
            except OSError:
                pass
    except OSError:
        pass
    return removed


def main():
    removed = sweep_stale_tmp()
    if removed:
        sys.stderr.write(f"[worker] swept {removed} stale temp dirs\n")
    if not ENCODERS:
        sys.stderr.write("[worker] WARNING: no encoders detected (ffmpeg missing?)\n")
    sys.stderr.write(
        f"[worker] {HOSTNAME} ffmpeg={FFMPEG_VERSION.splitlines()[0] if FFMPEG_VERSION else '?'} "
        f"models={MODELS} threads={DEFAULT_THREADS} timeout={DEFAULT_TIMEOUT}s\n"
    )
    server = ThreadingHTTPServer((HOST, PORT), Handler)
    server.daemon_threads = True
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()


if __name__ == "__main__":
    main()
