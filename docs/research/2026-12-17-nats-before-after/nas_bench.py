#!/usr/bin/env python3
# Runs on the NAS as the user, no Docker: one fibre-recorder binary on 127.0.0.1, data on the disks.
# nas_bench.py BINARY WORKDIR PORT PLAYLIST_URL SYNC N IDLE
import json, os, subprocess, sys, time, urllib.request, urllib.error, datetime, shutil

binary, work, port, playlist, sync, n, idle = sys.argv[1], sys.argv[2], int(sys.argv[3]), sys.argv[4], sys.argv[5], int(sys.argv[6]), int(sys.argv[7])
base = "http://127.0.0.1:%d/api/v1" % port
data, rec = os.path.join(work, "data"), os.path.join(work, "rec")
shutil.rmtree(work, ignore_errors=True)
os.makedirs(rec)
env = dict(os.environ, FIBRE_RECORDER_EXPOSURE="internet", FIBRE_RECORDER_TRUSTED_PROXIES="127.0.0.1/32",
           FIBRE_RECORDER_LISTEN="127.0.0.1:%d" % port, FIBRE_RECORDER_PATHS_DATA=data, FIBRE_RECORDER_PATHS_RECORDINGS=rec,
           FIBRE_RECORDER_STORAGE_SYNC=sync, FIBRE_RECORDER_NAME="bench", PATH=os.path.expanduser("~/frbench/fakebin") + ":" + os.environ["PATH"])
out = {"binary": os.path.basename(binary), "sync": sync, "n": n, "phases": {}}
proc = None
token = None


def call(method, path, body=None, timeout=60):
    d = json.dumps(body).encode() if body is not None else None
    r = urllib.request.Request(base + path, data=d, method=method)
    r.add_header("X-Forwarded-Proto", "https")
    r.add_header("X-Forwarded-For", "192.168.1.10")
    if d is not None:
        r.add_header("Content-Type", "application/json")
    if token:
        r.add_header("Authorization", "Bearer " + token)
    try:
        with urllib.request.urlopen(r, timeout=timeout) as x:
            raw = x.read()
            return x.status, (json.loads(raw.decode()) if raw else None)
    except urllib.error.HTTPError as e:
        return e.code, None


def start():
    global proc, token
    t0 = time.time()
    proc = subprocess.Popen([binary, "serve"], env=env, stdout=open(os.path.join(work, "log"), "a"), stderr=subprocess.STDOUT)
    while not os.path.exists(os.path.join(data, "admin-token")):
        if proc.poll() is not None:
            raise SystemExit("the recorder ended: see " + os.path.join(work, "log"))
        time.sleep(0.05)
    token = open(os.path.join(data, "admin-token")).read().strip()
    while True:
        try:
            if call("GET", "/info", timeout=2)[0] == 200:
                return round(time.time() - t0, 2)
        except Exception:
            pass
        if proc.poll() is not None:
            raise SystemExit("the recorder ended: see " + os.path.join(work, "log"))
        time.sleep(0.05)


def io():
    d = {}
    for line in open("/proc/%d/io" % proc.pid):
        k, v = line.split(":")
        d[k] = int(v)
    return d


def mem():
    d = {}
    for line in open("/proc/%d/status" % proc.pid):
        if line.startswith(("VmRSS", "VmHWM")):
            d[line.split(":")[0]] = int(line.split()[1])
    return d


def phase(label, fn):
    a, t = io(), time.time()
    x = fn() or {}
    b = io()
    x.update({"seconds": round(time.time() - t, 1), "write_bytes": b["write_bytes"] - a["write_bytes"],
              "syscw": b["syscw"] - a["syscw"], "read_bytes": b["read_bytes"] - a["read_bytes"], "mem_kb": mem()})
    out["phases"][label] = x
    print(label, json.dumps(x), file=sys.stderr, flush=True)


def pct(lat):
    lat = sorted(lat)
    return {"median_ms": round(lat[len(lat) // 2], 1), "p95_ms": round(lat[int(len(lat) * .95)], 1), "max_ms": round(lat[-1], 1)}


out["start_s"] = start()
time.sleep(15)
out["mem_start_kb"] = mem()
s, p = call("POST", "/playlists", {"name": "Lab", "url": playlist})
assert s in (200, 201), s
for _ in range(300):
    s, c = call("GET", "/channels")
    if c and c["items"]:
        break
    time.sleep(0.2)
chans = [c["id"] for c in c["items"] if not c.get("gone_at")]
start0 = (datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(days=1)).replace(minute=0, second=0, microsecond=0)
ids = []


def book():
    lat, codes = [], {}
    for i in range(n):
        st = start0 + datetime.timedelta(minutes=20 * i)
        b = {"channel_id": chans[i % len(chans)], "title": "Bench %d" % i, "start_at": st.strftime("%Y-%m-%dT%H:%M:%SZ"),
             "end_at": (st + datetime.timedelta(minutes=15)).strftime("%Y-%m-%dT%H:%M:%SZ"),
             "padding_before_seconds": 0, "padding_after_seconds": 0}
        t = time.time()
        s, r = call("POST", "/recordings", b)
        lat.append((time.time() - t) * 1000)
        codes[str(s)] = codes.get(str(s), 0) + 1
        if s in (200, 201):
            ids.append(r["id"])
    return dict(pct(lat), codes=codes)


phase("book", book)


def reads():
    lat = []
    for _ in range(50):
        t = time.time()
        call("GET", "/recordings?limit=200")
        lat.append((time.time() - t) * 1000)
    return pct(lat)


phase("list", reads)


def cancel_delete():
    lat = []
    for i in ids[: len(ids) // 2]:
        t = time.time()
        call("POST", "/recordings/%s/cancel" % i, {})
        lat.append((time.time() - t) * 1000)
        call("DELETE", "/recordings/%s" % i)
    return pct(lat)


phase("cancel", cancel_delete)
phase("idle", lambda: time.sleep(idle))
proc.terminate()
proc.wait(30)
out["data_kb"] = subprocess.check_output(["du", "-sk", data]).decode().split()[0]
out["restart_s"] = start()
time.sleep(15)
out["mem_restart_kb"] = mem()
proc.terminate()
proc.wait(30)
shutil.rmtree(work, ignore_errors=True)
print(json.dumps(out))
