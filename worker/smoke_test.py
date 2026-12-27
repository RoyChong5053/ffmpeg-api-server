#!/usr/bin/env python3
"""Self-contained smoke test for ffmpeg_worker.py.

Starts the worker on a test port, exercises probe/convert/chat stub/
healthz//v1/models, verifies outputs decode with ffmpeg, tears down.
No modeldeck / one-api involved — direct to worker only.

Usage: python3 smoke_test.py [--port 11550]
"""

import argparse
import base64
import json
import os
import signal
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
WORKER = os.path.join(HERE, "ffmpeg_worker.py")


def http_json(method, url, payload=None, timeout=130, token=None):
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("Content-Type", "application/json")
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return resp.status, json.loads(resp.read().decode())


def wait_healthy(base, proc, timeout=15):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"worker exited early rc={proc.returncode}")
        try:
            with urllib.request.urlopen(base + "/healthz", timeout=2) as resp:
                if resp.status == 200:
                    return
        except (urllib.error.URLError, ConnectionError, TimeoutError):
            time.sleep(0.3)
    raise RuntimeError("worker did not become healthy in time")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=11550)
    args = ap.parse_args()
    base = f"http://127.0.0.1:{args.port}"

    env = dict(os.environ, FFMPEG_WORKER_PORT=str(args.port), FFMPEG_WORKER_HOST="127.0.0.1")
    proc = subprocess.Popen([sys.executable, WORKER], env=env,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    failures = []
    tmp = tempfile.mkdtemp(prefix="ffsmoke_")
    try:
        wait_healthy(base, proc)
        print("[ok] worker healthy")

        # probe
        _, probe = http_json("POST", base + "/v1/ffmpeg", {"op": "probe"})
        assert probe["status"] == "ok", probe
        assert "ffmpeg" in probe["models"], probe
        print(f"[ok] probe: models={probe['models']} cores={probe['cores']}")

        # generate a noisy test image (encoders need real content)
        src = os.path.join(tmp, "src.png")
        subprocess.run(
            ["ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi",
             "-i", "testsrc2=size=1280x720:rate=1:duration=1", "-frames:v", "1", src],
            check=True,
        )
        raw = open(src, "rb").read()
        print(f"[ok] test image {len(raw)} bytes")

        # convert to every advertised format
        _, probe2 = http_json("POST", base + "/v1/ffmpeg", {"op": "probe"})
        for label in probe2["models"]:
            if not label.startswith("ffmpeg-"):
                continue
            fmt = label.removeprefix("ffmpeg-")
            req = {
                "model": label, "v": 1, "op": "convert",
                "job_id": f"smoke-{fmt}",
                "input": {"name": "src.png", "data_b64": base64.b64encode(raw).decode()},
                "params": {"format": fmt, "strip_meta": True},
                "timeout_sec": 120,
            }
            _, resp = http_json("POST", base + "/v1/ffmpeg", req)
            if resp["status"] != "ok":
                failures.append(f"convert {fmt}: {resp}")
                continue
            out_path = os.path.join(tmp, f"out.{fmt}")
            open(out_path, "wb").write(base64.b64decode(resp["output"]["data_b64"]))
            # verify it decodes
            dec = subprocess.run(
                ["ffmpeg", "-hide_banner", "-loglevel", "error", "-i", out_path,
                 "-frames:v", "1", "-f", "null", "-"],
                capture_output=True, text=True,
            )
            if dec.returncode != 0:
                failures.append(f"{fmt} output does not decode: {dec.stderr[:200]}")
                continue
            ratio = resp["out_bytes"] / max(resp["in_bytes"], 1)
            print(f"[ok] {fmt}: {resp['in_bytes']} -> {resp['out_bytes']} bytes "
                  f"({ratio:.1%}) in {resp['elapsed_ms']}ms enc={resp['encoder']}")

        # resize + rotate params
        req = {
            "model": "ffmpeg-webp", "op": "convert", "job_id": "smoke-resize",
            "input": {"name": "src.png", "data_b64": base64.b64encode(raw).decode()},
            "params": {"format": "webp", "quality": 80,
                       "resize": {"max_w": 640, "max_h": 480}, "rotate": 90},
        }
        _, resp = http_json("POST", base + "/v1/ffmpeg", req)
        assert resp["status"] == "ok", resp
        out = os.path.join(tmp, "resized.webp")
        open(out, "wb").write(base64.b64decode(resp["output"]["data_b64"]))
        probe_dim = subprocess.run(
            ["ffprobe", "-v", "error", "-select_streams", "v:0",
             "-show_entries", "stream=width,height", "-of", "csv=p=0", out],
            capture_output=True, text=True, check=True,
        )
        dims = probe_dim.stdout.strip().replace(",", "x")
        # 1280x720 rotated 90 -> 720x1280, fit into 640x480 -> 270x480
        if dims not in ("270x480", "480x270"):
            failures.append(f"resize/rotate dims unexpected: {dims}")
        else:
            print(f"[ok] resize+rotate: {dims}")

        # error cases
        _, resp = http_json("POST", base + "/v1/ffmpeg",
                            {"model": "ffmpeg-webp", "op": "convert",
                             "input": {"name": "x", "data_b64": "not!base64"},
                             "params": {"format": "webp"}})
        if resp["status"] != "error":
            failures.append(f"invalid base64 should error, got {resp}")
        else:
            print("[ok] invalid base64 -> structured error")

        _, resp = http_json("POST", base + "/v1/ffmpeg",
                            {"model": "ffmpeg-webp", "op": "convert",
                             "input": {"name": "x", "data_b64": base64.b64encode(raw).decode()},
                             "params": {"format": "tiff"}})
        if resp["status"] not in ("error", "unsupported_encoder"):
            failures.append(f"unsupported format should error, got {resp}")
        else:
            print(f"[ok] unsupported format -> {resp['status']}")

        _, resp = http_json("POST", base + "/v1/ffmpeg",
                            {"model": "ffmpeg-webp", "op": "convert",
                             "input": {"name": "x", "data_b64": base64.b64encode(raw).decode()},
                             "params": {"format": "webp", "extra_args": ["-y"]}})
        if resp["status"] != "error":
            failures.append(f"extra_args should be rejected in v1, got {resp}")
        else:
            print("[ok] extra_args rejected")

        # chat stub (one-api channel testing)
        _, chat = http_json("POST", base + "/v1/chat/completions",
                            {"model": "ffmpeg", "messages": [{"role": "user", "content": "2 + 2 = ?"}]})
        assert chat["choices"][0]["message"]["content"] == "4", chat
        print("[ok] chat stub")

        # /v1/models
        _, models = http_json("GET", base + "/v1/models")
        ids = [m["id"] for m in models["data"]]
        assert "ffmpeg" in ids, models
        print(f"[ok] /v1/models: {ids}")
    finally:
        proc.send_signal(signal.SIGINT)
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
        _, stderr = proc.communicate()
        for line in (stderr or "").splitlines()[-3:]:
            print(f"[worker] {line}")
        subprocess.run(["rm", "-rf", tmp])

    if failures:
        print("\nFAILURES:")
        for f in failures:
            print(" -", f)
        sys.exit(1)
    print("\nSMOKE OK")


if __name__ == "__main__":
    main()
