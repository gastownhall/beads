#!/usr/bin/env python3
"""dashboard.py: reads the machine, job and tracker files (local files only: no ssh, no tracker calls) for the tabbed page.

Imported by tabs.py for the Machines, Jobs and Health tabs. Run as a program it writes dashboard.html, now a redirect to
actions-map.html#machines."""
import csv, glob, html, json, os, re, sys, time
from datetime import datetime, timedelta

HERE = os.path.dirname(os.path.abspath(__file__))   # the page modules
sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "scripts"))
import blconfig as C   # settings: config/README.md
DATA, OUT, HOME = C.DATA, C.OUT, C.HOME
IDLE_BELOW = 25      # CPU % under which a sample counts as idle
FULL_ABOVE = 90      # CPU % over which a sample counts as full
LOOP_STALE_MIN = 8   # loop counts as dead when the log is older than this
RECENT_HOURS = 3
MACHINES = [("this-pc", "This PC"), (C.PC2, os.environ.get("BL_PC2_LABEL") or "PC 2"), ("server", "Server")]   # BL_PC2_NAME, BL_PC2_LABEL
NOW = datetime.now()

def esc(x): return html.escape(str(x), quote=True)
def p(*a): return os.path.join(DATA, *a)
def read(path):
    try:
        with open(path, encoding="utf-8", errors="replace") as f: return f.read()
    except OSError: return ""
def jload(path):
    try: return json.loads(read(path)) or []
    except ValueError: return []
def cut(s, n): s = " ".join(str(s).split()); return s if len(s) <= n else s[:n - 1] + "..."
def nodata(): return '<p class="muted">no data yet</p>'
def table(head, rows, num=()):
    if not rows: return nodata()
    h = "".join(f'<th{" class=n" if i in num else ""}>{esc(c)}</th>' for i, c in enumerate(head))
    b = "".join("<tr>" + "".join(f'<td{" class=n" if i in num else ""}>{c}</td>' for i, c in enumerate(r)) + "</tr>" for r in rows)
    return f'<div class="scroll"><table><tr>{h}</tr>{b}</table></div>'
def pdt(s):
    try: return datetime.strptime(s, "%Y-%m-%d %H:%M")
    except ValueError: return None
def utc_local(s):
    try:
        d = datetime.strptime(s[:19], "%Y-%m-%dT%H:%M:%S")
        return d + (datetime.now() - datetime.utcnow())
    except ValueError: return None

# ---- data
usage = {}
for r in csv.DictReader(read(p("usage.csv")).splitlines()):
    t = pdt(r.get("time", ""))
    if not t: continue
    def num(k):
        try: return float(r.get(k) or "")
        except ValueError: return None
    usage.setdefault(r.get("machine"), []).append(dict(t=t, cpu=num("cpu_percent"), mem=num("mem_percent"), jobs=num("jobs"), cores=num("cores"), down="unreachable" in str(r.values())))
issues = jload(p("snapshot", "issues.json"))
ready = jload(p("snapshot", "ready.json"))
log_text = read(p("sync-loop.log"))
log_lines = log_text.splitlines()
log_path = p("sync-loop.log")
log_mtime = datetime.fromtimestamp(os.path.getmtime(log_path)) if os.path.exists(log_path) else None

# dates for log lines: headers "== HH:MM:SS" counted back from the log's modified time
stamped = []; cur = None; hdrs = []
for i, l in enumerate(log_lines):
    m = re.match(r"== (\d\d):(\d\d):(\d\d)", l)
    if m: hdrs.append((i, int(m[1]), int(m[2]), int(m[3])))
if log_mtime and hdrs:
    ref = log_mtime; times = {}
    for i, h, mi, s in reversed(hdrs):
        d = ref.replace(hour=h, minute=mi, second=s, microsecond=0)
        if d > ref + timedelta(minutes=2): d -= timedelta(days=1)
        times[i] = d; ref = d
    last = None
    for i, l in enumerate(log_lines):
        if i in times: last = times[i]
        stamped.append((last, l))
else:
    stamped = [(None, l) for l in log_lines]

def last_ready_lines():
    out = []
    for f in sorted(glob.glob(os.path.join(OUT, "build-runs", "cut-*.log")), key=lambda x: int((re.search(r"cut-(\d+)", x) or [0, 0])[1]) * 10 + ("attempt" not in x)):
        t = read(f); m = re.findall(r"READY TO PUBLISH:[^\n]*", t)
        out.append((os.path.basename(f), m[-1].strip() if m else "(no READY line yet)", t))
    return out
cuts = last_ready_lines()

# ---- a. header
loop_alive = os.path.exists(p("sync-loop.pid")) and log_mtime is not None and (NOW - log_mtime) < timedelta(minutes=LOOP_STALE_MIN)
hdr = [f"<p>Written {esc(NOW.strftime('%Y-%m-%d %H:%M:%S'))}. "]
hdr.append('The 3-minute loop is <b class="%s">%s</b>' % (("ok", "alive") if loop_alive else ("bad", "NOT running")))
hdr.append(f" (log last changed {esc(log_mtime.strftime('%H:%M')) if log_mtime else 'never'}).</p>")
if cuts:
    n, line, _ = cuts[-1]
    hdr.append(f"<p>Latest build cut: <b>{esc(n)}</b>. Result line: {esc(cut(line, 200))}</p>")
    yes = [c for c in cuts if re.search(r"READY TO PUBLISH:\s*yes", c[1])]
    if yes:
        n2, _, t2 = yes[-1]
        mm = re.search(r"published (\w+)", t2); mb = re.search(r"build (\d+)", t2)
        hdr.append(f"<p>Newest cut that says yes: <b>{esc(n2)}</b>" + (f", build {esc(mb[1])}" if mb else "") + (f", base {esc(mm[1])}" if mm else "") + ".</p>")
    else: hdr.append("<p>No cut log says yes yet.</p>")
else: hdr.append(nodata())

# ---- b. machines now
cards = []
for key, label in MACHINES:
    rows = usage.get(key, [])
    if not rows: cards.append(f'<div class="card"><h3>{label}</h3><p class="muted">no data yet</p></div>'); continue
    r = rows[-1]
    if r["down"] or r["cpu"] is None:
        body = '<p class="bad">not reachable</p>'
        good = [x for x in rows if not x["down"] and x["cpu"] is not None]
        if good: body += f'<p class="muted">last answer {esc(good[-1]["t"].strftime("%H:%M"))}: CPU {good[-1]["cpu"]:.0f}%</p>'
    else:
        body = f'<p class="big">{r["cpu"]:.0f}%<span> CPU</span></p><p>Memory {r["mem"]:.0f}%<br>{r["jobs"]:.0f} job processes, {r["cores"]:.0f} cores</p>'
    cards.append(f'<div class="card"><h3>{label}</h3>{body}<p class="muted">sample {esc(r["t"].strftime("%Y-%m-%d %H:%M"))}</p></div>')
machines_html = '<div class="cards">' + "".join(cards) + "</div>"

# ---- c. use
def stats(rows):
    v = [x["cpu"] for x in rows if x["cpu"] is not None and not x["down"]]
    if not v: return None
    return dict(n=len(v), avg=sum(v) / len(v), idle=100 * sum(c < IDLE_BELOW for c in v) / len(v), full=100 * sum(c > FULL_ABOVE for c in v) / len(v))
def spark(rows):
    day = [x for x in rows if x["t"].date() == NOW.date() and x["cpu"] is not None and not x["down"]]
    W, H = 300, 70
    s = f'<svg viewBox="0 0 {W} {H}" role="img" aria-label="CPU percent over today, scale 0 to 100"><rect width="{W}" height="{H}" fill="#f6f7f9"/>'
    for g in (25, 50, 75, 90):
        y = H - g * H / 100; s += f'<line x1="0" x2="{W}" y1="{y:.1f}" y2="{y:.1f}" stroke="#d5d9e0" stroke-width="0.5"/>'
    if len(day) >= 2:
        pts = " ".join(f"{(x['t'].hour * 60 + x['t'].minute) / 1440 * W:.1f},{H - x['cpu'] * H / 100:.1f}" for x in day)
        s += f'<polyline fill="none" stroke="#1f5fa8" stroke-width="1.5" points="{pts}"/>'
    elif day:
        s += f'<circle cx="{(day[0]["t"].hour*60+day[0]["t"].minute)/1440*W:.1f}" cy="{H-day[0]["cpu"]*H/100:.1f}" r="2" fill="#1f5fa8"/>'
    return s + '</svg><div class="muted axis"><span>00:00</span><span>12:00</span><span>24:00</span></div>'
def day_gaps(rows):
    """Today's answered samples, each with the seconds it stands for (time to the next sample, 10 min at most)."""
    d = sorted((x for x in rows if x["t"].date() == NOW.date() and not x["down"] and x["cpu"] is not None and x["cores"]), key=lambda x: x["t"])
    out = []
    for i, x in enumerate(d):
        if i + 1 < len(d): gap = (d[i + 1]["t"] - x["t"]).total_seconds()
        elif i: gap = (x["t"] - d[i - 1]["t"]).total_seconds()
        else: gap = 0
        out.append((x, min(gap, 600)))
    return out
def free_ch(rows):
    return sum((100 - x["cpu"]) / 100 * x["cores"] * gap / 3600 for x, gap in day_gaps(rows))
nready = len(ready)
free_tot = 0.0
use_rows = []; sentences = []; charts = []
for key, label in MACHINES:
    rows = usage.get(key, [])
    day = [x for x in rows if x["t"].date() == NOW.date()]
    hour = [x for x in rows if x["t"] >= NOW - timedelta(hours=1)]
    sd, sh = stats(day), stats(hour)
    f = lambda s, k: f"{s[k]:.0f}%" if s else "-"
    use_rows.append([esc(label), f(sh, "avg"), f(sh, "idle"), f(sh, "full"), str(sh["n"]) if sh else "0", f(sd, "avg"), f(sd, "idle"), f(sd, "full"), str(sd["n"]) if sd else "0", "%.1f" % free_ch(rows)])
    free_tot += free_ch(rows)
    if key == "this-pc" and sh:   # tests run on the server and PC2; this PC keeps the build step, editing and one review window
        sentences.append(f"{label}: mostly idle is expected; average {sh['avg']:.0f}% in the last hour" + (f", over {FULL_ABOVE}% for {sh['full']:.0f}% of it: check what runs here outside a build step" if sh["full"] >= 50 else "") + ".")
    elif sh and sh["idle"] >= 50 and nready:
        sentences.append(f"{label} was under {IDLE_BELOW}% for {sh['idle']:.0f}% of the last hour while {nready} actions are ready to start.")
    elif sh and sh["full"] >= 50:
        sentences.append(f"{label} was over {FULL_ABOVE}% for {sh['full']:.0f}% of the last hour: it is full, do not add work there.")
    elif sh: sentences.append(f"{label} looks reasonably used in the last hour (average {sh['avg']:.0f}%).")
    elif rows and rows[-1]["down"]: sentences.append(f"{label} did not answer at the last sample.")
    else: sentences.append(f"{label}: no samples in the last hour.")
    charts.append(f'<div class="chart"><h4>{esc(label)}: CPU % today</h4>{spark(rows)}</div>')
use_html = table(["Machine", "Hour avg CPU", "Hour idle share", "Hour full share", "Hour samples", "Day avg CPU", "Day idle share", "Day full share", "Day samples", "Free core-hours today"], use_rows, num=range(1, 10)) \
    + f'<p><b>Free capacity today: {free_tot:.1f} core-hours</b> across the three machines (unused CPU x cores x time between samples).</p><p class="muted">Idle share: samples under {IDLE_BELOW}% CPU. Full share: samples over {FULL_ABOVE}%.</p><div class="cards">' + "".join(charts) + "</div><ul>" + "".join(f"<li>{esc(s)}</li>" for s in sentences) + "</ul>"
if not usage: use_html = nodata()

# ---- d. jobs
def jobs_tsv():
    out = []
    for l in read(p("jobs.tsv")).splitlines():
        c = l.split("\t")
        if len(c) >= 8: out.append(c)
    return out
def collected_names(): return {os.path.basename(d) for d in glob.glob(p("collected", "*")) if os.path.isdir(d)}
def collected_index():
    """Permanent record written by collect.sh (collected/index.tsv: finished_at, job, exit, branch_sha, pushed)."""
    out = []
    for l in read(p("collected", "index.tsv")).splitlines():
        c = l.split("\t")
        if len(c) >= 5 and c[1].strip():
            out.append(dict(t=pdt(c[0].strip()), job=c[1].strip(), exit=c[2].strip(), branch=c[3].strip(), pushed=c[4].strip()))
    return out
cn = collected_names()
col_idx = collected_index()
jobs_rows = jobs_tsv()
def jobrow(name):
    for c in reversed(jobs_rows):
        if name in (c[3], f"{c[2]}-{c[3]}", "astra-" + c[3], "grok-" + c[3], "opus-" + c[3], "agy-" + c[3], "agys-" + c[3]):
            return c
    return None
live = []
rt = read(p("running.tsv")).splitlines()[1:]
for l in rt:
    c = l.split(",")
    if len(c) >= 5: live.append(c)
_ACT_RE = re.compile(r"(?<![A-Za-z0-9])" + re.escape(C.PREFIX) + r"\d+(?![0-9])")
running = []
for c in live:
    jr = jobrow(c[2]); act = (jr[4] if jr else "") or c[4]
    if not _ACT_RE.search(act or ""): act = jr[4] if jr else ""
    running.append([esc(c[2]), esc(c[1]), esc(jr[2] if jr else "not from job.sh"), esc(act), esc(c[3]), esc(c[0][11:])])
run_html = table(["Job", "Machine", "Kind", "Action", "Started", "Seen at"], running) if rt else nodata()
live_names = {c[2].lower() for c in live}
live_acts = {a for c in live for a in _ACT_RE.findall((jobrow(c[2])[4] if jobrow(c[2]) else c[4]) or "")}
def norm(a): return re.sub("^" + re.escape(C.BRANCH_PREFIX.lower()) + "/", "", a.lower())
claimed = []
for i in issues:
    if i.get("status") != "in_progress": continue
    a = norm(i.get("assignee") or ""); am = re.match(r"A\d+", i.get("title", "")); an = am[0] if am else ""
    if not a: continue  # in progress from the register with nobody assigned is a status, not a claim
    if an and an in live_acts: continue
    if a and any(a == norm(n) or a in norm(n) or norm(n) in a for n in live_names): continue
    u = utc_local(i.get("updated_at", ""))
    claimed.append((u or datetime.min, [esc(an or i.get("id")), esc(i.get("assignee") or "(nobody)"), esc(u.strftime("%m-%d %H:%M") if u else ""), esc(cut(i.get("title", ""), 90))]))
claimed.sort(key=lambda x: x[0])
claimed_html = (table(["Action", "Claimed by", "Last update", "Title"], [r for _, r in claimed]) if claimed else '<p class="muted">None.</p>') if issues else nodata()
fin = []; fin_jobs = []   # fin_jobs: the same jobs without their free text (job, exit, branch, pushed)
_idx_by = {x["job"]: x for x in col_idx}
for t, l in stamped:
    if l.startswith("COLLECTED ") and (t is None or t.date() == NOW.date()):
        m = re.match(r"COLLECTED (\S+) \((.*?)\):(.*?) \| (.*?) \| files in", l)
        if m:
            job, ex, br, res = m.groups(); pushed = "yes" if "(pushed" in br else "no"
            rec = _idx_by.get(job)
            if rec and rec.get("t") and rec["t"].date() != NOW.date(): continue
            fin_jobs.append(dict(t=(rec["t"] if rec and rec.get("t") else t), job=job, exit=ex, branch=re.sub(r"\(pushed[^)]*\)", "", br).strip(), pushed=pushed))
            fin.append([esc((rec["t"] if rec and rec.get("t") else t).strftime("%H:%M") if (rec and rec.get("t")) or t else "?"), esc(job), esc(cut(re.sub(r"\(pushed[^)]*\)", "", br).strip(), 80)), esc(cut(res, 180)), pushed])
        else: fin.append([esc(t.strftime("%H:%M") if t else "?"), esc(cut(l, 200)), "", "", "?"])
fin_html = table(["Time", "Job", "Branch@sha", "Result line", "On GitHub"], fin)
if not fin:
    nd = sum(1 for d in glob.glob(p("collected", "*")) if os.path.isdir(d) and datetime.fromtimestamp(os.path.getmtime(d)).date() == NOW.date())
    fin_html = '<p class="muted">The loop log (last 400 lines) holds no COLLECTED lines today. %d report folders in collected/ were written today.</p>' % nd

# ---- e. needs the lead
need = []
cutoff = NOW - timedelta(hours=RECENT_HOURS)
for t, l in stamped:
    if re.search(r"FAILED|GAVE UP|REFUSED|not reachable", l) and (t is None or t >= cutoff):
        need.append([esc(t.strftime("%H:%M") if t else "?"), esc(cut(l, 220))])
need_html = table(["Time", "Log line"], need) if need else '<p class="muted">Nothing in the last %d hours.</p>' % RECENT_HOURS
if not log_lines: need_html = nodata()
unplanned = [[esc(i.get("id")), esc(i.get("status")), esc(i.get("assignee") or ""), esc(cut(i.get("title", ""), 110))] for i in issues if i.get("status") != "closed" and not re.match(r"A\d+:", i.get("title", ""))]
land = [[esc(cut(l, 260))] for l in read(os.path.join(OUT, "land-queue.txt")).splitlines() if l.strip()]

# ---- f. ready
pri = sorted(ready, key=lambda i: (i.get("priority", 9), i.get("title", "")))
ready_rows = [[esc(i.get("id")), esc(i.get("priority", "")), esc(cut(i.get("title", ""), 120))] for i in pri]
cmd = "bash scripts/job.sh start &lt;" + C.PC2 + "|astra|grok&gt; &lt;NAME&gt; &lt;action&gt; &lt;base-or-repo-dir&gt; &lt;brief-file&gt;"

# ---- g. notes
notes = []
for i in issues:
    for c in i.get("comments") or []:
        notes.append((c.get("created_at", ""), i, c))
notes.sort(key=lambda x: x[0], reverse=True)
note_rows = []
for ts, i, c in notes[:15]:
    u = utc_local(ts)
    note_rows.append([esc(u.strftime("%m-%d %H:%M") if u else ts), esc(cut(i.get("title", ""), 40)), esc(c.get("author", "")), esc(cut(c.get("text", ""), 200))])

def summary():
    return f"dashboard written {NOW.strftime('%H:%M:%S')}: {len(running)} running, {len(claimed)} stale claims, {len(fin)} finished today, {len(ready)} ready"

if __name__ == "__main__":
    # Machines and jobs are tabs of the one page that actions-map.py writes with tabs.py, from the
    # data and functions above. This command keeps working: it leaves dashboard.html as a redirect to that page.
    sys.path.insert(0, HERE); import tabs
    tabs.write_redirect(p("dashboard.html"))
    print(summary())
