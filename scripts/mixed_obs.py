#!/usr/bin/env python3
"""Mixed-fleet observation: fire N conversions through one-api, record per-job host/elapsed."""
import base64, json, os, sys, time, urllib.request, urllib.error
from concurrent.futures import ThreadPoolExecutor, as_completed

ONEAPI = os.environ.get("ONEAPI_BASE", "http://192.168.10.2:3000")
TOKEN = open(os.environ.get("ONEAPI_TOKEN_FILE", "/tmp/opencode/oneapi_e2e_token")).read().strip()
IMG = sys.argv[1] if len(sys.argv) > 1 else os.path.expanduser("~/Pictures/wallpapers/AbbeyGardens.jpg")
N = int(sys.argv[2]) if len(sys.argv) > 2 else 24
MODEL = os.environ.get("FF_MODEL", "ffmpeg-avif")
FMT = MODEL.split("-", 1)[1]

raw = open(IMG, "rb").read()
b64 = base64.b64encode(raw).decode()
print(f"image={os.path.basename(IMG)} ({len(raw)}B) model={MODEL} n={N}")

def one(i):
    body = json.dumps({
        "model": MODEL, "v": 1, "op": "convert", "job_id": f"obs{i}",
        "input": {"name": os.path.basename(IMG), "data_b64": b64},
        "params": {"format": FMT, "quality": 28, "speed": 4, "strip_meta": True},
        "timeout_sec": 480,
    }).encode()
    req = urllib.request.Request(ONEAPI + "/v1/ffmpeg", data=body,
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + TOKEN})
    t0 = time.time()
    try:
        r = json.load(urllib.request.urlopen(req, timeout=600))
        return {"host": r.get("host"), "elapsed": r.get("elapsed_ms", 0),
                "in": r.get("in_bytes", 0), "out": r.get("out_bytes", 0),
                "wall": round(time.time() - t0, 2), "err": None}
    except Exception as e:
        return {"host": None, "elapsed": 0, "in": 0, "out": 0,
                "wall": round(time.time() - t0, 2), "err": str(e)[:150]}

results = []
with ThreadPoolExecutor(max_workers=4) as ex:
    futs = [ex.submit(one, i) for i in range(N)]
    for f in as_completed(futs):
        r = f.result()
        results.append(r)
        tag = r["host"] or "ERROR"
        print(f"  [{len(results):2d}/{N}] {tag:<12} enc_ms={r['elapsed']:>6} wall={r['wall']:>6}s"
              + (f"  ERR: {r['err']}" if r["err"] else f"  {r['in']}->{r['out']}B"))

hosts = {}
for r in results:
    hosts[r["host"] or "ERROR"] = hosts.get(r["host"] or "ERROR", 0) + 1
print("\n=== distribution:", hosts)
per_host = {}
for r in results:
    if r["host"] and not r["err"]:
        per_host.setdefault(r["host"], []).append(r["elapsed"])
for h, ts in sorted(per_host.items()):
    ts.sort()
    avg = sum(ts) / len(ts)
    print(f"  {h:<12} n={len(ts):>2}  avg={avg:>7.0f}ms  min={ts[0]:>6}ms  max={ts[-1]:>6}ms")
ok = [r for r in results if not r["err"]]
if ok:
    ratio = sum(r["out"] for r in ok) / sum(r["in"] for r in ok)
    print(f"  ratio={ratio*100:.1f}%  errors={N - len(ok)}")
