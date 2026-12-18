#!/usr/bin/env python3
"""build_times.py: recorded times of the builds, and estimates made only from them (for actions-map.py).

collect(out_dir, takeover_path, store_path, now) -> dict with
  builds:  {n: {line_start, line_ready, proof, cut_start, steps: {step: end}, rcs: {step: rc}, cut_end, cut_done,
                cut_ok, failed: [steps], publish}}   (datetimes; a missing time is simply absent, never invented)
  running: {build, start, phase} or None          (out/cut.lock, when its owner is alive and the cut is not finished)
  typical_cut: (seconds, basis, [builds]) or None  median of the last 5 completed cuts
  typical_gap: (seconds, basis, [builds]) or None  median gap between the last 6 published builds (fallback: cut finishes)
Sources, in this order of trust: out/build-runs/<n>/ (.rc file times + the seconds inside, `cut-build: HH:MM:SS step rc=N`
lines in its logs), out/build-runs/cut-<n>.log, out/cut.lock, TAKEOVER.md. The year is BL_YEAR or the current one (the sources write none); this PC's local time.
Here out/ is the project's work folder (BL_OUT).
What is found is kept in store_path (build-times.json): a fresh source value beats a stored one; the store only fills gaps.
Any source that fails to parse leaves its times missing and prints one line to stderr.
"""
import json, os, re, sys
from datetime import datetime, timedelta
from statistics import median

YEAR = int(os.environ.get("BL_YEAR") or datetime.now().year)
STEPS = ["a_affected", "b_build", "c_medium", "d_checks", "e_print", "f_timing"]
FIELDS = ("line_ready", "cut_start", "cut_end", "publish")
STAMP = r"(\d{1,2} (?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) ~?\d\d:\d[\dx])"

def warn(msg): print(f"build_times: {msg}", file=sys.stderr)

def stamp(s):
    s = s.replace("~", "")
    if s.endswith("x"): s = s[:-1] + "0"
    return datetime.strptime(f"{YEAR} {s}", "%Y %d %b %H:%M")

def _read(path):
    with open(path, "rb") as f: return f.read().decode("utf-8", errors="replace").replace("\r\n", "\n")

def _mtime(p): return datetime.fromtimestamp(os.path.getmtime(p))

# ---------------------------------------------------------------- out/build-runs/<n>
def read_run(d, not_before=None):
    """Steps of one cut folder. not_before: a cut running now started then; older .rc files are from an earlier cut."""
    steps, rcs, starts = {}, {}, []
    for k in STEPS:
        p = os.path.join(d, k + ".rc")
        if not os.path.isfile(p): continue
        try:
            m = re.match(r"\s*(\w+) rc=(\d+) (\d+)s", _read(p))
            end = _mtime(p)
            if not m or (not_before and end < not_before): continue
            rc, secs = int(m[2]), int(m[3])
            rcs[k] = rc
            if rc == 9 and secs == 0: continue      # placeholder written for a step that never ran
            steps[k] = end; starts.append(end - timedelta(seconds=secs))
        except (OSError, ValueError) as e: warn(f"{p}: {e}")
    # `cut-build: HH:MM:SS step rc=N in XmYs` lines fill steps whose .rc is gone
    try: logs = [f for f in os.listdir(d) if f.endswith(".log")]
    except OSError as e: warn(f"{d}: {e}"); logs = []
    for f in logs:
        p = os.path.join(d, f)
        try:
            ref = _mtime(p)
            for m in re.finditer(r"cut-build: (\d\d:\d\d:\d\d) (\w+) rc=(\d+) in (\d+)m(\d+)s", _read(p)):
                k = m[2]
                if k not in STEPS or k in steps: continue
                t = datetime.combine(ref.date(), datetime.strptime(m[1], "%H:%M:%S").time())
                if t > ref + timedelta(minutes=1): t -= timedelta(days=1)
                if not_before and t < not_before: continue
                steps[k] = t; rcs.setdefault(k, int(m[3]))
                starts.append(t - timedelta(minutes=int(m[4]), seconds=int(m[5])))
        except (OSError, ValueError) as e: warn(f"{p}: {e}")
    r = {"steps": steps, "rcs": rcs}
    if starts: r["cut_start"] = min(starts)
    return r

def finish(r):
    """A cut is done when its window checks and print compare both ran; ok when both are rc=0 (and the build was)."""
    rcs, steps = r.get("rcs", {}), r.get("steps", {})
    r["cut_done"] = all(k in steps for k in ("d_checks", "e_print"))
    if r["cut_done"]:
        r["cut_end"] = max(steps.values())
        r["failed"] = [k for k in STEPS if rcs.get(k, 0) not in (0,) and k in ("b_build", "d_checks", "e_print")]
        r["cut_ok"] = not r["failed"]
    return r

def read_cut_logs(out_dir, builds):
    """Old out/build-runs/cut-<n>.log (whole-cut tables, no clock times): the file time is when the cut ended."""
    base = os.path.join(out_dir, "build-runs")
    for f in os.listdir(base):
        m = re.match(r"cut-(\d+)\.log$", f)
        if not m: continue
        n = int(m[1]); p = os.path.join(base, f)
        try:
            t = _read(p)
            if "READY TO PUBLISH" not in t: continue
            b = builds.setdefault(n, {"steps": {}, "rcs": {}})
            if "cut_end" not in b:
                b["cut_end"] = _mtime(p); b["cut_done"] = True; b["cut_ok"] = "READY TO PUBLISH: yes" in t
                b["failed"] = [] if b["cut_ok"] else ["see " + f]
        except (OSError, ValueError) as e: warn(f"{p}: {e}")

# ---------------------------------------------------------------- out/cut.lock
def _alive(winpid):
    """True/False when Windows can say, None when it cannot (then the lock is believed)."""
    try:
        import ctypes
        k = ctypes.windll.kernel32
        h = k.OpenProcess(0x1000, False, int(winpid))      # PROCESS_QUERY_LIMITED_INFORMATION
        if not h: return False if ctypes.GetLastError() == 87 else None   # 87: no such process
        code = ctypes.c_ulong(); ok = k.GetExitCodeProcess(h, ctypes.byref(code)); k.CloseHandle(h)
        return (code.value == 259) if ok else None            # 259: STILL_ACTIVE
    except Exception: return None

def read_lock(out_dir):
    p = os.path.join(out_dir, "cut.lock")
    if not os.path.isfile(p): return None
    try:
        kv = dict(l.split("=", 1) for l in _read(p).split("\n") if "=" in l)
        n = int(kv["build"])
        start = datetime.fromtimestamp(int(kv["start"])) if kv.get("start", "").isdigit() else stamp(kv["started"].strip())
        if kv.get("winpid") and _alive(kv["winpid"].strip()) is False: return None
        return dict(build=n, start=start, phase=kv.get("phase", "").strip())
    except (OSError, ValueError, KeyError) as e:
        warn(f"{p}: {e}"); return None

def read_train_lock(out_dir, now=None):
    """Detect an active build train running its server medium proof before cut.lock exists (train.lock + train-status.txt)."""
    lock = os.path.join(out_dir, "train.lock")
    stf = os.path.join(out_dir, "train-status.txt")
    if not os.path.isfile(lock) or not os.path.isfile(stf): return None
    now = now or datetime.now()
    try:
        if (now - _mtime(lock)).total_seconds() > 3 * 3600: return None
        txt = _read(stf).strip()
        m = re.match(r"^" + STAMP + r"\s+build\s+(\d+):\s*(.+)$", txt)
        if not m: return None
        body = m[3].strip()
        if body.startswith(("STOP:", "PUBLISHED", "dry run", "nothing new")): return None
        n = int(m[2])
        if n >= 9000: return None
        return dict(build=n, start=stamp(m[1]), phase="proving", detail=body)
    except (OSError, ValueError):
        return None
def proof_state(text):
    t = text.lower()
    if re.search(r"\b(failed|red)\b", t): return "red"
    if re.search(r"medium[^;]*\b(green|passed)\b|\b(green|passed)\b[^;]*medium", t): return "green"
    if re.search(r"pending|started|running|queued", t): return "running"
    return None

def read_takeover(path, builds):
    try: t = _read(path)
    except OSError as e: warn(f"{path}: {e}"); return
    def put(n, k, v):
        b = builds.setdefault(n, {"steps": {}, "rcs": {}})
        b.setdefault("_tk", {}).setdefault(k, v)   # first (newest, top of the file) mention wins
    for m in re.finditer(r"PUBLISHED build (\d+)\s*(?:=\s*\w+\s*)?\(" + STAMP, t):
        try: put(int(m[1]), "publish", stamp(m[2]))
        except ValueError as e: warn(f"TAKEOVER publish line: {e}")
    for m in re.finditer(STAMP + r":?\*?\*?\s+PUBLISHED build (\d+)\b", t):
        try: put(int(m[2]), "publish", stamp(m[1]))
        except ValueError as e: warn(f"TAKEOVER publish line: {e}")
    for m in re.finditer(r"BUILD (\d+) LINE = \S+ @ \w+ \(" + STAMP + r";?([^)]*)\)", t):
        try:
            put(int(m[1]), "line_ready", stamp(m[2]))
            ps = proof_state(m[3])
            if ps: put(int(m[1]), "proof", ps)
        except ValueError as e: warn(f"TAKEOVER line entry: {e}")

# ---------------------------------------------------------------- store
def _iso(d): return d.strftime("%Y-%m-%dT%H:%M:%S")
def _uniso(s): return datetime.strptime(s, "%Y-%m-%dT%H:%M:%S")

def load_store(path):
    if not os.path.isfile(path): return {}
    try:
        raw = json.loads(_read(path))
        out = {}
        for n, b in raw.get("builds", {}).items():
            x = {k: _uniso(b[k]) for k in FIELDS if b.get(k)}
            x["steps"] = {k: _uniso(v) for k, v in (b.get("steps") or {}).items()}
            x["rcs"] = {k: int(v) for k, v in (b.get("rcs") or {}).items()}
            if b.get("proof"): x["proof"] = b["proof"]
            if "cut_ok" in b: x["cut_ok"] = bool(b["cut_ok"])
            out[int(n)] = x
        return out
    except (OSError, ValueError, AttributeError, TypeError) as e:
        warn(f"{path} does not parse ({e}); sources only, the file is left untouched"); return None

def save_store(path, builds):
    data = {"note": "times seen by build_times.py; a time once seen is kept when its log is deleted. Local time, year " + str(YEAR) + ".",
            "builds": {}}
    for n in sorted(builds):
        b = builds[n]; x = {k: _iso(b[k]) for k in FIELDS if b.get(k)}
        if b.get("steps"): x["steps"] = {k: _iso(v) for k, v in sorted(b["steps"].items())}
        if b.get("rcs"): x["rcs"] = dict(sorted(b["rcs"].items()))
        if b.get("proof"): x["proof"] = b["proof"]
        if b.get("cut_ok") is not None and b.get("cut_end"): x["cut_ok"] = bool(b["cut_ok"])
        if x: data["builds"][str(n)] = x
    body = json.dumps(data, indent=1)
    try:
        if os.path.isfile(path) and _read(path) == body: return
        tmp = path + ".tmp"
        with open(tmp, "w", encoding="utf-8", newline="\n") as f: f.write(body)
        os.replace(tmp, path)
    except OSError as e: warn(f"{path}: {e}")

# ---------------------------------------------------------------- estimates
def fmt_dur(sec):
    m = int(round(sec / 60))
    if m < 90: return f"{m} min"
    return f"{m // 60} h {m % 60:02d} min" if m % 60 else f"{m // 60} h"

def _ranges(ns):
    ns = sorted(ns); out = []; i = 0
    while i < len(ns):
        j = i
        while j + 1 < len(ns) and ns[j + 1] == ns[j] + 1: j += 1
        out.append(str(ns[i]) if i == j else f"{ns[i]}-{ns[j]}"); i = j + 1
    return ", ".join(out)

def typical_cut(builds):
    done = [n for n in sorted(builds) if builds[n].get("cut_ok") and builds[n].get("cut_start") and builds[n].get("cut_end")]
    last = done[-5:]
    if not last: return None
    secs = median((builds[n]["cut_end"] - builds[n]["cut_start"]).total_seconds() for n in last)
    return secs, f"median of the last {len(last)} completed cuts (builds {_ranges(last)}): {fmt_dur(secs)}", last

def typical_gap(builds):
    def gaps(key, ns):
        ns = ns[-6:]
        g = [(builds[b][key] - builds[a][key]).total_seconds() for a, b in zip(ns, ns[1:]) if b == a + 1]
        return [x for x in g if x > 0], ns
    pub = [n for n in sorted(builds) if builds[n].get("publish")]
    g, ns = gaps("publish", pub)
    if len(g) >= 3:
        s = median(g)
        return s, f"median of the gaps between the last {len(ns)} published builds ({_ranges(ns)}): {fmt_dur(s)}", ns
    cut = [n for n in sorted(builds) if builds[n].get("cut_done") and builds[n].get("cut_end")]
    g2, ns2 = gaps("cut_end", cut)
    if not g2: return None
    s = median(g2)
    return (s, f"median of the gaps between the cut finishes of builds {_ranges(ns2)}: {fmt_dur(s)} "
               f"(publish times are recorded for {len(g)} pair{'s' if len(g) != 1 else ''} of consecutive builds only, "
               "so the cut finish stands in for the publish)", ns2)

# ---------------------------------------------------------------- main entry
def collect(out_dir, takeover_path, store_path, now=None):
    now = now or datetime.now()
    builds = {}
    try: running = read_lock(out_dir) or read_train_lock(out_dir, now)
    except Exception as e: warn(f"cut.lock: {e}"); running = None
    base = os.path.join(out_dir, "build-runs")
    try: names = os.listdir(base)
    except OSError as e: warn(f"{base}: {e}"); names = []
    for f in names:
        if not re.fullmatch(r"\d+", f) or int(f) >= 9000: continue   # 9001.. are test cuts; suffixed folders are attempts
        n = int(f)
        try:
            nb = running["start"] - timedelta(seconds=5) if running and running["build"] == n else None
            builds[n] = read_run(os.path.join(base, f), nb)
        except Exception as e: warn(f"build-runs/{f}: {e}")
    try: read_cut_logs(out_dir, builds)
    except Exception as e: warn(f"cut logs: {e}")
    try: read_takeover(takeover_path, builds)
    except Exception as e: warn(f"TAKEOVER: {e}")
    if running:
        b = builds.setdefault(running["build"], {"steps": {}, "rcs": {}})
        if running.get("phase") == "proving": b.setdefault("line_ready", running["start"])
        else: b["cut_start"] = running["start"]
    # merge with the store: fresh beats stored; a running re-cut drops stored step ends from before its start
    stored = load_store(store_path)
    for n, s in (stored or {}).items():
        b = builds.setdefault(n, {"steps": {}, "rcs": {}})
        recut = bool(running and running["build"] == n)
        tk = b.get("_tk", {})
        for k, v in s.get("steps", {}).items():
            if k in b["steps"] or (recut and v < running["start"]): continue
            b["steps"][k] = v
            if k in s.get("rcs", {}): b["rcs"].setdefault(k, s["rcs"][k])
        for k in ("line_ready", "publish", "proof"):
            if k in s and k not in b and k not in tk: b[k] = s[k]
        if not recut:
            if "cut_start" in s and "cut_start" not in b: b["cut_start"] = s["cut_start"]
            if "cut_end" in s and not b["steps"] and "cut_end" not in b:   # a cut known only from an old cut-<n>.log
                b["cut_end"] = s["cut_end"]; b["cut_ok"] = s.get("cut_ok"); b["cut_done"] = True; b["failed"] = []
    for n, b in builds.items():
        b.update(b.pop("_tk", {}))                 # TAKEOVER lines are fresh sources too
        if running and running["build"] == n:
            b["steps"] = {k: v for k, v in b["steps"].items() if v >= running["start"] - timedelta(seconds=5)}
            for k in ("cut_end", "cut_ok", "cut_done", "failed"): b.pop(k, None)
        if b.get("steps"): finish(b)
        else: b.setdefault("cut_done", "cut_end" in b)
        firsts = [b[k] for k in ("line_ready", "cut_start") if b.get(k)]
        if firsts: b["line_start"] = min(firsts)
    if running:   # the lock's cut has finished (its last steps are written after its start): not running any more
        b = builds[running["build"]]
        if b.get("cut_done"): running = None
        else: b.pop("cut_end", None); b.pop("cut_ok", None)
    if stored is not None: save_store(store_path, builds)
    return dict(builds=builds, running=running, typical_cut=typical_cut(builds), typical_gap=typical_gap(builds), now=now)

if __name__ == "__main__":
    sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "scripts")); import blconfig as C
    r = collect(C.OUT, C.home_file("BL_TAKEOVER_FILE", "TAKEOVER.md"), os.path.join(C.DATA, "build-times.json"))
    for n in sorted(r["builds"])[-10:]:
        b = r["builds"][n]
        print(n, {k: (v.strftime("%d %b %H:%M") if isinstance(v, datetime) else v) for k, v in b.items() if k not in ("steps", "rcs")})
    print("running:", r["running"]); print("cut:", r["typical_cut"] and r["typical_cut"][1]); print("gap:", r["typical_gap"] and r["typical_gap"][1])
