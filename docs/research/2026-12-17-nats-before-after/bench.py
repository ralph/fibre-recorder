#!/usr/bin/env python3
"""Same workload against one fibre-recorder image; prints JSON with timings, RSS and IO per phase.

bench.py TAG PORT SYNC N IDLE [--strace]
  TAG   frcmp:12 or frcmp:13
  SYNC  storage.sync for rc.13 ("always", "2m"); ignored by rc.12
  N     bookings
  IDLE  seconds of idle measurement
"""
import json, os, subprocess, sys, time, urllib.request, urllib.error, statistics, datetime, re

tag, port, sync, n, idle = sys.argv[1], int(sys.argv[2]), sys.argv[3], int(sys.argv[4]), int(sys.argv[5])
use_strace = "--strace" in sys.argv
lan = subprocess.check_output(["ipconfig", "getifaddr", "en0"], text=True).strip()
name = f"frbench-{tag.split(':')[1]}-{sync}-{n}{'-st' if use_strace else ''}"
vol = name + "-data"
base = f"http://127.0.0.1:{port}/api/v1"
out = {"tag": tag, "sync": sync, "n": n, "strace": use_strace, "phases": {}}


def sh(*a, check=True):
    return subprocess.run(a, capture_output=True, text=True, check=check).stdout


def call(method, path, body=None, token=None, timeout=30):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(base + path, data=data, method=method)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    if token:
        req.add_header("Authorization", "Bearer " + token)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read()
            return r.status, (json.loads(raw) if raw else None)
    except urllib.error.HTTPError as e:
        raw = e.read()
        try:
            return e.code, json.loads(raw)
        except Exception:
            return e.code, None


def proc_io():
    d = {}
    for line in sh("docker", "exec", name, "cat", "/proc/1/io").splitlines():
        k, v = line.split(":")
        d[k.strip()] = int(v)
    return d


def mem():
    d = {}
    for line in sh("docker", "exec", name, "cat", "/proc/1/status").splitlines():
        if line.startswith(("VmRSS", "VmHWM", "Threads")):
            k, v = line.split(":")
            d[k] = int(v.split()[0])
    return d


def data_size():
    s = sh("docker", "exec", name, "sh", "-c", "du -sk /config; du -sk /config/* 2>/dev/null")
    return s.strip().splitlines()


strace_proc = None


def strace_start():
    global strace_proc
    if not use_strace:
        return
    sh("docker", "rm", "-f", name + "-st", check=False)
    strace_proc = subprocess.Popen(
        ["docker", "run", "--rm", "--name", name + "-st", f"--pid=container:{name}", "--cap-add", "SYS_PTRACE",
         "--security-opt", "seccomp=unconfined", "frstrace", "strace", "-c", "-f", "-p", "1",
         "-e", "trace=fsync,fdatasync,write,pwrite64,writev,read,pread64,openat,renameat,ftruncate,unlinkat"],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    time.sleep(3)


def strace_stop():
    global strace_proc
    if not strace_proc:
        return None
    sh("docker", "kill", "-s", "INT", name + "-st", check=False)
    _, err = strace_proc.communicate(timeout=60)
    strace_proc = None
    calls = {}
    for line in err.splitlines():
        m = re.match(r"\s*[\d.]+\s+[\d.]+\s+\d+\s+(\d+)\s+(?:\d+\s+)?(\w+)$", line)
        if m and m.group(2) != "total":
            calls[m.group(2)] = int(m.group(1))
    return calls


def phase(label, fn):
    io0, t0 = proc_io(), time.time()
    strace_start()
    extra = fn() or {}
    st = strace_stop()
    io1, t1 = proc_io(), time.time()
    p = {"seconds": round(t1 - t0, 2), **{k: io1[k] - io0[k] for k in ("wchar", "syscw", "write_bytes", "rchar", "syscr", "read_bytes")}}
    if st is not None:
        p["syscalls"] = st
    p.update(extra)
    p["mem_kb"] = mem()
    out["phases"][label] = p
    print(label, json.dumps(p), file=sys.stderr, flush=True)


def wait_ready(limit=120):
    t0 = time.time()
    while time.time() - t0 < limit:
        try:
            s, _ = call("GET", "/info", token=token, timeout=2)
            if s == 200:
                return round(time.time() - t0, 2)
        except Exception:
            pass
        time.sleep(0.1)
    raise SystemExit("not ready")


# --- start fresh
sh("docker", "rm", "-f", name, check=False)
sh("docker", "volume", "rm", "-f", vol, check=False)
env = ["-e", f"FIBRE_RECORDER_STORAGE_SYNC={sync}"] if tag.endswith(":13") else []
t_start = time.time()
sh("docker", "run", "-d", "--name", name, "-p", f"127.0.0.1:{port}:8080", "-v", f"{vol}:/config", "--tmpfs", "/recordings:uid=1000,gid=1000",
   *env, tag)
token = None
for _ in range(200):
    r = subprocess.run(["docker", "exec", name, "cat", "/config/admin-token"], capture_output=True, text=True)
    if r.returncode == 0 and r.stdout.strip():
        token = r.stdout.strip()
        break
    time.sleep(0.1)
out["start_ready_s"] = round(wait_ready() + (time.time() - t_start) * 0, 2)
time.sleep(20)
out["mem_after_start_kb"] = mem()

# --- library
def add_playlist():
    s, p = call("POST", "/playlists", {"name": "Lab", "url": f"http://{lan}:8091/list.m3u"}, token)
    assert s in (200, 201), (s, p)
    for _ in range(300):
        s, c = call("GET", "/channels", token=token)
        if s == 200 and c["items"]:
            return {"channels": len(c["items"])}
        time.sleep(0.2)
    raise SystemExit("no channels")


phase("playlist", add_playlist)
_, ch = call("GET", "/channels", token=token)
chans = [c["id"] for c in ch["items"] if not c.get("gone_at")]
out["usable_channels"] = len(chans)


def pair():
    ok, lat = 0, []
    for i in range(20):
        s, c = call("POST", "/pairing-codes", {}, token)
        t = time.time()
        s2, _ = call("POST", "/pair", {"code": c["code"], "device_name": f"Device {i}", "person_name": f"Person {i}"})
        lat.append((time.time() - t) * 1000)
        ok += s2 in (200, 201)
    return {"ok": ok, "lat_ms_median": round(statistics.median(lat), 1)}


phase("pair_20", pair)

start0 = (datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(days=1)).replace(minute=0, second=0, microsecond=0)
ids = []


def book():
    lat, codes = [], {}
    for i in range(n):
        st = start0 + datetime.timedelta(minutes=20 * i)  # the server records two at a time at most
        body = {"channel_id": chans[i % len(chans)], "title": f"Bench {i}", "start_at": st.isoformat().replace("+00:00", "Z"),
                "end_at": (st + datetime.timedelta(minutes=15)).isoformat().replace("+00:00", "Z"),
                "padding_before_seconds": 0, "padding_after_seconds": 0}
        t = time.time()
        s, r = call("POST", "/recordings", body, token)
        lat.append((time.time() - t) * 1000)
        codes[s] = codes.get(s, 0) + 1
        if s in (200, 201):
            ids.append(r["id"])
        elif "first_error" not in out:
            out["first_error"] = [s, r, body["channel_id"], body["start_at"]]
    lat.sort()
    return {"codes": codes, "lat_ms_median": round(lat[len(lat) // 2], 1), "lat_ms_p95": round(lat[int(len(lat) * .95)], 1),
            "lat_ms_max": round(lat[-1], 1)}


phase(f"book_{n}", book)


def reads():
    lat = []
    for _ in range(100):
        t = time.time()
        s, r = call("GET", "/recordings?limit=200", token=token)
        lat.append((time.time() - t) * 1000)
    lat.sort()
    return {"lat_ms_median": round(lat[50], 1), "lat_ms_p95": round(lat[95], 1)}


phase("list_100x", reads)


def cancel_delete():
    lat, codes = [], {}
    half = ids[: len(ids) // 2]
    for i in half:
        t = time.time()
        s, _ = call("POST", f"/recordings/{i}/cancel", {}, token)
        lat.append((time.time() - t) * 1000)
        codes["cancel %d" % s] = codes.get("cancel %d" % s, 0) + 1
        s, _ = call("DELETE", f"/recordings/{i}", token=token)
        codes["delete %d" % s] = codes.get("delete %d" % s, 0) + 1
    lat.sort()
    return {"codes": codes, "cancel_lat_ms_median": round(lat[len(lat) // 2], 1)}


phase(f"cancel_delete_{n // 2}", cancel_delete)


def record_now():
    s, r = call("POST", "/recordings", {"channel_id": chans[0], "now": True, "duration_seconds": 120, "title": "Live"}, token)
    assert s in (200, 201), (s, r)
    rid = r["id"]
    for _ in range(400):
        time.sleep(1)
        s, r = call("GET", f"/recordings/{rid}", token=token)
        if r and r.get("status") not in ("scheduled", "recording", "finalizing"):
            return {"status": r.get("status")}
    return {"status": "timeout"}


if not use_strace:
    phase("record_now_120s", record_now)
phase(f"idle_{idle}s", lambda: time.sleep(idle))
out["data_kb"] = data_size()

# --- restart with history
sh("docker", "stop", "-t", "30", name)
t0 = time.time()
sh("docker", "start", name)
out["restart_ready_s"] = wait_ready()
out["restart_total_s"] = round(time.time() - t0, 2)
time.sleep(20)
out["mem_after_restart_kb"] = mem()
print(json.dumps(out))
sh("docker", "rm", "-f", name, check=False)
sh("docker", "volume", "rm", "-f", vol, check=False)
