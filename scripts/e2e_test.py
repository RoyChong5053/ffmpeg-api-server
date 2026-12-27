#!/usr/bin/env python3
"""E2E test: one-api /v1/ffmpeg -> modeldeck -> ffmpeg worker.

Usage:
  ONEAPI_BASE=http://192.168.10.2:3000 ONEAPI_TOKEN=sk-... python3 e2e_test.py [--model ffmpeg-avif]

Proves the full chain: request enters one-api, Distribute routes by model
capability label to an ffmpeg channel, the worker on the target machine
converts, and the response passes back through one-api verbatim. The
response's `host` field names the machine that did the work.
"""

import argparse
import base64
import json
import os
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

BASE = os.environ.get("ONEAPI_BASE", "http://192.168.10.2:3000").rstrip("/")
TOKEN = os.environ.get("ONEAPI_TOKEN", "")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--model", default="ffmpeg-avif", help="capability label to request")
    ap.add_argument("--format", default=None, help="target format (default: from model label)")
    ap.add_argument("--quality", type=int, default=None)
    ap.add_argument("--size", default="1920x1080", help="test image size WxH")
    ap.add_argument("--timeout", type=float, default=600)
    args = ap.parse_args()

    if not TOKEN:
        print("ERROR: set ONEAPI_TOKEN (one-api user token with ffmpeg-* model access)")
        sys.exit(2)

    fmt = args.format or args.model.removeprefix("ffmpeg-")
    tmp = tempfile.mkdtemp(prefix="ffe2e_")
    src = os.path.join(tmp, "e2e_src.png")
    subprocess.run(
        ["ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi",
         "-i", f"testsrc2=size={args.size}:rate=1:duration=1", "-frames:v", "1", src],
        check=True,
    )
    raw = open(src, "rb").read()
    print(f"test image: {args.size}, {len(raw)} bytes")

    params = {"format": fmt, "strip_meta": True}
    if args.quality is not None:
        params["quality"] = args.quality
    req = {
        "model": args.model, "v": 1, "op": "convert",
        "job_id": f"e2e-{int(time.time())}",
        "input": {"name": "e2e_src.png", "data_b64": base64.b64encode(raw).decode()},
        "params": params,
        "timeout_sec": min(int(args.timeout) - 30, 500),
    }

    http_req = urllib.request.Request(
        BASE + "/v1/ffmpeg",
        data=json.dumps(req).encode(),
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + TOKEN},
    )
    t0 = time.time()
    try:
        with urllib.request.urlopen(http_req, timeout=args.timeout) as resp:
            status_code = resp.status
            body = resp.read().decode()
    except urllib.error.HTTPError as exc:
        body = exc.read().decode()
        print(f"HTTP {exc.code} from one-api:\n{body[:1000]}")
        sys.exit(1)
    wall = time.time() - t0

    data = json.loads(body)
    print(f"HTTP {status_code} in {wall:.1f}s wall")
    if data.get("status") != "ok":
        print("convert failed:", json.dumps(data, indent=2)[:800])
        sys.exit(1)

    out_path = os.path.join(tmp, data["output"]["name"])
    open(out_path, "wb").write(base64.b64decode(data["output"]["data_b64"]))
    dec = subprocess.run(
        ["ffmpeg", "-hide_banner", "-loglevel", "error", "-i", out_path,
         "-frames:v", "1", "-f", "null", "-"],
        capture_output=True, text=True,
    )
    if dec.returncode != 0:
        print("output does not decode:", dec.stderr[:300])
        sys.exit(1)

    ratio = data["out_bytes"] / max(data["in_bytes"], 1)
    print(f"E2E OK: host={data['host']} encoder={data['encoder']} "
          f"{data['in_bytes']} -> {data['out_bytes']} bytes ({ratio:.1%}) "
          f"in {data['elapsed_ms']}ms; output decodes cleanly")
    print(f"output saved: {out_path}")


if __name__ == "__main__":
    main()
