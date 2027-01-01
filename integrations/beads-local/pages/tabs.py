#!/usr/bin/env python3
"""tabs.py: the one tabbed page of Beads Local (docs/DESIGN.md sections 2 and 3).

Writes nothing itself: actions-map.py parses the registers and calls build() here, which returns the whole page
(header, tab bar, six tabs). The Actions and History tabs are actions-map.py's own blocks; Machines, Jobs and Health
use dashboard.py's data and functions (imported: dashboard.py only writes when run as a program).
Local files only: no ssh, no tracker calls. Free text written by jobs (result lines, tracker comments, titles of
issues filed by a job) is never put on the page: job names, branches, action numbers and register titles only.
Run: python tabs.py   (same as python actions-map.py)
"""
import os, re, sys, json, importlib.util
from datetime import datetime, timedelta

HERE = os.path.dirname(os.path.abspath(__file__))
TABS = [("actions", "Actions"), ("builds", "Builds"), ("machines", "Machines"), ("jobs", "Jobs"), ("history", "History"), ("health", "Health")]
KEEP_FREE = 15        # per cent of this PC that stays free (owner's rule)
STALE_LIST_MIN = 15   # running.tsv older than this is not "running now"
STEP_NAMES = [("a_affected", "affected tests"), ("b_build", "build"), ("c_medium", "medium proof"), ("d_checks", "window checks"),
              ("e_print", "print compare"), ("f_timing", "timing")]
ACCENT = "#1f5fa8"
BRANCH_PREFIX = os.environ.get("BL_BRANCH_PREFIX", "job")   # branches of jobs are <prefix>/<job name>
PC2 = os.environ.get("BL_PC2_NAME") or "pc2"   # the second PC's name in the data files

def load_actions_map():
    """actions-map.py has a hyphen in its name; load it once under the name actions_map."""
    if "actions_map" in sys.modules: return sys.modules["actions_map"]
    spec = importlib.util.spec_from_file_location("actions_map", os.path.join(HERE, "actions-map.py"))
    m = importlib.util.module_from_spec(spec); sys.modules["actions_map"] = m; spec.loader.exec_module(m)
    return m

def hours(sec): return f"{sec / 3600:.1f} h"
def mins(sec):
    m = int(sec // 60)
    return f"{m} min" if m < 60 else (f"{m // 60} h {m % 60:02d} min" if m < 2880 else f"{m // 1440} days")
def empty(text): return f'<p class="muted empty">{text}</p>'
def guard(name, fn):
    """A tab that cannot be built says so; the other tabs still appear."""
    try: return fn()
    except Exception as e:
        print(f"tabs: {name} tab failed: {type(e).__name__}: {e}", file=sys.stderr)
        return dict(html=f'<p class="bad">The {name} tab could not be built: {type(e).__name__}: {str(e)[:200]}</p>', n="!")

# ================================================================ Builds
def branch_of(text):
    m = re.search(r"\b((?:" + re.escape(BRANCH_PREFIX) + r"|server|" + re.escape(PC2) + r")/[\w./-]+)", text)
    if not m: return None, None
    s = re.search(r"\b[0-9a-f]{7,12}\b", text[m.end():])
    return m[1].rstrip("."), (s[0] if s else "")

def builds_tab(am, dash, D, F):
    esc, BTB = am.esc, am.BTB
    acts = D["actions"]; ids = {a["id"] for a in acts}
    def links(xs): return ", ".join(f'<a href="#{x}" class="jl">{x}</a>' if x in ids else x for x in sorted(xs, key=lambda x: int(x[1:])))
    op = [a for a in acts if a["kind"] == "open"]
    allb = sorted(set(BTB) | set(F["_fut"]) | set(F["_pubs"]))
    TL = am.timeline(allb)
    wait = []
    for x in D["land"]["wait"]:
        if x["text"].startswith("#"): continue
        b, sha = branch_of(x["text"])
        if b: wait.append((b, sha, x["actions"]))
    seen = {}
    for b, sha, a in wait: seen[b] = (b, sha, a)   # a later line of the same branch replaces the earlier one
    wait = list(seen.values())
    top = ('<div class="card" style="margin-top:12px"><h3>Built, waiting to be merged <span class="muted">(' + str(len(wait)) + ' branches in land-queue.txt, oldest first)</span></h3>'
           + (dash.table(["Branch", "Commit", "Actions"], [[esc(b), esc(sha), links(a) or '<span class="muted">none named</span>'] for b, sha, a in wait])
              if wait else empty("Nothing is waiting. A branch a job has finished appears here until the lead merges it into a build.")) + "</div>")
    cards = []
    for n in sorted(allb, reverse=True):
        b = BTB.get(n) or {}; tl = TL.get(n) or {}
        st = tl.get("state", "planned")
        h = [f'<div class="card bcard"><h3>Build {n} <span class="st st-{st.replace(" ", "-")}">{esc(st)}</span></h3>']
        if tl.get("line"): h.append(f'<p class="muted" title="{esc(tl.get("tip", ""))}">{tl["line"]}</p>')
        dl = []
        if b.get("line_ready"): dl.append(("Line ready", am.tf(b["line_ready"], True)))
        if b.get("cut_start"): dl.append(("Cut started", am.tf(b["cut_start"], True)))
        if b.get("cut_end"): dl.append(("Cut finished", am.tf(b["cut_end"], True)))
        if b.get("cut_start") and b.get("cut_end"): dl.append(("Cut took", am.dur((b["cut_end"] - b["cut_start"]).total_seconds())))
        elif n == am.RUN and b.get("cut_start"): dl.append(("Elapsed", am.dur((am.NOW - b["cut_start"]).total_seconds())))
        if b.get("publish"): dl.append(("Published", am.tf(b["publish"], True)))
        elif tl.get("expected") and st != "published" and not tl.get("line"): dl.append(("Expected", "about " + am.tf(tl["expected"], True) + " (estimate)"))
        if dl: h.append('<dl class="meta">' + "".join(f"<dt>{esc(k)}</dt><dd>{esc(v)}</dd>" for k, v in dl) + "</dl>")
        rcs = b.get("rcs") or {}
        res = []
        for k, lab in STEP_NAMES:
            if k not in rcs: continue
            rc = rcs[k]
            if rc == 0: res.append(f'<span class="res ok">{lab}: passed</span>')
            elif rc == 9 and k not in (b.get("steps") or {}): res.append(f'<span class="res">{lab}: did not run</span>')
            elif k in (b.get("failed") or []) or (k == "b_build" and not b.get("cut_done")): res.append(f'<span class="res no">{lab}: failed (code {rc})</span>')
            else: res.append(f'<span class="res" title="does not fail the cut (build_times.py: only build, window checks and print compare do)">{lab}: code {rc}</span>')
        if b.get("proof") and st != "published": res.append(f'<span class="res {"ok" if b["proof"] == "green" else "no" if b["proof"] == "red" else ""}">line proof: {esc(b["proof"])}</span>')
        h.append('<div class="reslist">' + "".join(res) + "</div>" if res else
                 empty("No cut recorded: the proof and window-check results appear here when this build is cut."))
        done = [a["id"] for a in acts if a["kind"] == "done" and a.get("done_build") == n]
        part = [a["id"] for a in acts if n in a.get("partly", [])]
        aimed = [a["id"] for a in op if n in a.get("builds", [])]
        merged = [x for x in D["land"]["done"] if x["merged"] == n]
        mb = []
        for x in merged:
            br, sha = branch_of(x["text"].split(":", 1)[-1] if x["text"].startswith("merged") else x["text"])
            if br and br not in mb: mb.append(br)
        rows = []
        if done: rows.append(("Finished in it", links(done)))
        if part: rows.append(("Partly in it", links(part)))
        if aimed: rows.append(("Open, aimed at it", links(aimed)))
        if merged: rows.append(("Merged in its line", links(D["inb"].get(n, set())) or "no action named"))
        if mb: rows.append(("Branches", "<br>".join(esc(x) for x in mb)))
        h.append('<dl class="meta what">' + "".join(f"<dt>{esc(k)}</dt><dd>{v}</dd>" for k, v in rows) + "</dl>" if rows else
                 empty("Nothing recorded for this build: its actions and branches appear here from the register and the land queue."))
        cards.append("".join(h) + "</div>")
    html = (f'<div class="cards bgrid">{"".join(cards)}</div>' if cards else empty("No builds recorded yet: one card per build appears here, newest first.")) + top
    return dict(html=html, n=len(cards))

# ================================================================ Machines
def chart24(rows, now, mark=None):
    """CPU % over the last 24 hours, inline SVG. The line breaks where the machine did not answer or samples are missing."""
    W, H, x0, x1, y0, y1 = 420, 120, 30, 414, 8, 96
    t0 = now - timedelta(hours=24)
    X = lambda t: x0 + (t - t0).total_seconds() / 86400 * (x1 - x0)
    Y = lambda v: y1 - max(0, min(100, v)) / 100 * (y1 - y0)
    s = [f'<svg viewBox="0 0 {W} {H}" role="img" aria-label="CPU per cent over the last 24 hours, scale 0 to 100"><rect x="{x0}" y="{y0}" width="{x1 - x0}" height="{y1 - y0}" fill="#f6f7f9"/>']
    for g in (0, 25, 50, 75, 100):
        s.append(f'<line x1="{x0}" x2="{x1}" y1="{Y(g):.1f}" y2="{Y(g):.1f}" stroke="#d5d9e0" stroke-width="0.6"/>')
        if g in (0, 50, 100): s.append(f'<text x="{x0 - 4}" y="{Y(g) + 3.5:.1f}" text-anchor="end">{g}</text>')
    tick = (t0 + timedelta(hours=1)).replace(minute=0, second=0, microsecond=0)
    while tick <= now:
        if tick.hour % 6 == 0:
            s.append(f'<line x1="{X(tick):.1f}" x2="{X(tick):.1f}" y1="{y0}" y2="{y1 + 3}" stroke="#d5d9e0" stroke-width="0.6"/><text x="{X(tick):.1f}" y="{y1 + 14}" text-anchor="middle">{tick:%H}:00</text>')
        tick += timedelta(hours=1)
    if mark is not None:
        s.append(f'<line x1="{x0}" x2="{x1}" y1="{Y(mark):.1f}" y2="{Y(mark):.1f}" stroke="#a4281c" stroke-width="0.8" stroke-dasharray="4 3"/>')
    pts = [x for x in rows if x["t"] >= t0]
    segs, cur, last = [], [], None
    for x in pts:
        ok = not x["down"] and x["cpu"] is not None
        if not ok or (last and (x["t"] - last).total_seconds() > 900):
            if cur: segs.append(cur)
            cur = []
        if ok: cur.append(x); last = x["t"]
    if cur: segs.append(cur)
    for g in segs:
        if len(g) == 1: s.append(f'<circle cx="{X(g[0]["t"]):.1f}" cy="{Y(g[0]["cpu"]):.1f}" r="1.5" fill="{ACCENT}"/>')
        else: s.append(f'<polyline fill="none" stroke="{ACCENT}" stroke-width="1.4" stroke-linejoin="round" points="' + " ".join(f'{X(x["t"]):.1f},{Y(x["cpu"]):.1f}' for x in g) + '"/>')
    if not segs: s.append(f'<text x="{(x0 + x1) / 2}" y="{(y0 + y1) / 2}" text-anchor="middle">no samples in the last 24 hours</text>')
    return "".join(s) + "</svg>"

def meter(label, v, mark=None, title=""):
    if v is None: return f'<div class="meter"><span>{label}</span><span class="track"></span><b>-</b></div>'
    over = mark is not None and v > mark
    return (f'<div class="meter" title="{title}"><span>{label}</span><span class="track"><i style="width:{max(0, min(100, v)):.0f}%{";background:#a4281c" if over else ""}"></i>'
            + (f'<u style="left:{mark}%"></u>' if mark is not None else "") + f'</span><b>{v:.0f}%</b></div>')

def job_machine(dash, name, branch=""):
    jr = dash.jobrow(name)
    if jr: return jr[1].strip()
    if branch.startswith(("server/", PC2 + "/")): return branch.split("/")[0]
    if name.startswith("agy-"): return "this-pc"
    if re.match(r"job[A-Za-z0-9._-]+", name): return PC2
    return "server" if name.startswith(("astra-", "grok-", "opus-", "agys-", "prove")) else ""

def finished_today(dash):
    """Jobs that ended today, newest first, one row per job: prefer true finish times from collected/index.tsv so late
    collection of an older job never pollutes today's list or duration; then sync-loop.log, then jobs.tsv fallback."""
    out, seen = [], set()
    idx_by = {x["job"]: x for x in getattr(dash, "col_idx", [])}
    def add_col(f):
        if f["job"] in seen: return
        # if index.tsv has the job's true finish timestamp, use it (and skip jobs that actually ended on an earlier day)
        rec = idx_by.get(f["job"])
        t = (rec["t"] if rec and rec.get("t") else f["t"])
        if t and t.date() != dash.NOW.date():
            seen.add(f["job"])
            j = dash.jobrow(f["job"])
            if j: seen.add(j[3]); seen.add(f"{j[2]}-{j[3]}")
            return
        seen.add(f["job"])
        j = dash.jobrow(f["job"]); st = dash.pdt(j[0]) if j else None
        if j: seen.add(j[3]); seen.add(f"{j[2]}-{j[3]}")
        br = f["branch"] or (rec["branch"] if rec else "")
        pu = f["pushed"] or (rec["pushed"] if rec else "")
        ex = f["exit"] or (rec["exit"] if rec else "")
        out.append(dict(t=t, job=f["job"], machine=job_machine(dash, f["job"], br), action=j[4].strip() if j else "", exit=ex,
                        took=(t - st).total_seconds() if st and t and t >= st else None, branch=br, pushed=pu, start=st))
    for f in reversed(getattr(dash, "col_idx", [])):
        if f["t"] and f["t"].date() == dash.NOW.date(): add_col(f)
    for f in reversed(dash.fin_jobs):
        add_col(f)
    for c in reversed(dash.jobs_rows):
        st = dash.pdt(c[0])
        if not (st and st.date() == dash.NOW.date() and c[7].strip() == "ended"): continue
        full = f"{c[2]}-{c[3]}"
        if {c[3], full} & seen: continue
        seen.update((c[3], full))
        # fallback when collected/ exists on disk but the COLLECTED line aged out of sync-loop.log
        col_hit = next((d for d in (full, c[3]) if d in dash.cn), None)
        end_t = datetime.fromtimestamp(os.path.getmtime(dash.p("collected", col_hit))) if col_hit else None
        out.append(dict(t=end_t, job=c[3], machine=c[1].strip(), action=c[4].strip(),
                        exit="collected" if col_hit else "",
                        took=(end_t - st).total_seconds() if end_t and end_t >= st else None,
                        branch="", pushed="", start=st))
    out.sort(key=lambda x: x["t"] or x["start"] or datetime.min, reverse=True)
    return out

def machines_tab(am, dash, D):
    esc = am.esc; now = dash.NOW; ids = {a["id"] for a in D["actions"]}
    nready = len(dash.ready)
    verdicts = dict(zip([k for k, _ in dash.MACHINES], dash.sentences))
    fin_by = {}
    for f in finished_today(dash): fin_by.setdefault(f["machine"], []).append(f)
    util, cards = [], []
    for key, label in dash.MACHINES:
        rows = dash.usage.get(key, [])
        gaps = dash.day_gaps(rows)
        tot = sum(g for _, g in gaps)
        idle = sum(g for x, g in gaps if x["cpu"] < dash.IDLE_BELOW); busy = tot - idle
        avg = sum(x["cpu"] * g for x, g in gaps) / tot if tot else None
        util.append([esc(label), f"{avg:.0f}%" if avg is not None else "-", hours(busy), hours(idle), str(len(fin_by.get(key, []))), "%.1f" % dash.free_ch(rows)])
        h = [f'<div class="card mcard"><h3>{esc(label)}</h3>']
        if not rows:
            h.append(empty("No samples yet: CPU and memory appear here once the 3-minute loop has reached this machine.") + "</div>"); cards.append("".join(h)); continue
        r = rows[-1]; age = (now - r["t"]).total_seconds()
        mark = 100 - KEEP_FREE if key == "this-pc" else None
        if r["down"] or r["cpu"] is None:
            good = [x for x in rows if not x["down"] and x["cpu"] is not None]
            h.append('<p class="bad">Not reachable at the last sample.</p>' + (f'<p class="muted">Last answer {esc(am.tf(good[-1]["t"], True))}: CPU {good[-1]["cpu"]:.0f}%, memory {good[-1]["mem"]:.0f}%</p>' if good else ""))
        else:
            h.append(meter("CPU now", r["cpu"], mark, f"the red mark is the {KEEP_FREE}% that stays free on this PC" if mark else ""))
            h.append(meter("Memory", r["mem"], mark))
            h.append(f'<p class="muted">{r["cores"]:.0f} cores, {r["jobs"]:.0f} job processes · sample {esc(am.tf(r["t"]))}'
                     + (f' <span class="bad">({mins(age)} old)</span>' if age > 600 else "") + (f' · red mark: {KEEP_FREE}% kept free' if mark else "") + '</p>')
        h.append(f'<h4>CPU over the last 24 hours</h4><div class="chart">{chart24(rows, now, mark)}</div>')
        live = [c for c in dash.live if c[1] == key]
        h.append(f"<h4>Running here now ({len(live)})</h4>")
        if live:
            jr = []
            for c in live:
                j = dash.jobrow(c[2]); act = (j[4] if j else "") or c[4]
                st = dash.pdt(c[3])
                act_parts = sorted(am.stagerule.action_ids(act), key=am.stagerule.anum) if act else []
                act_html = "/".join(f'<a href="#{esc(x)}" class="jl">{esc(x)}</a>' if x in ids else esc(x) for x in act_parts) if act_parts else (esc(act) or "-")
                jr.append([esc(c[2]), act_html, esc(mins((now - st).total_seconds())) if st else "-"])
            h.append(dash.table(["Job", "Action", "Running for"], jr))
        else: h.append(empty("No job is running here. Jobs appear with their action number and how long they have run."))
        # what the machine itself reports, read from its own process list every round (usage.sh -> seen.tsv), so a check run
        # or a leftover process shows even when no agent registered it as a job
        _seen = [l.split(",") for l in dash.read(dash.p("seen.tsv")).splitlines()[1:]]
        _seen = [c for c in _seen if len(c) >= 6 and c[1] == key]
        if _seen:
            h.append(f'<h4>Seen on the machine ({esc(_seen[0][0][11:])}, from its own process list)</h4>')
            h.append(dash.table(["What", "Processes", "Oldest", "Cores in use now"],
                [[esc(c[2]), esc(c[3]), esc(mins(float(c[4] or 0) * 60)), esc(c[5])] for c in sorted(_seen, key=lambda c: -float(c[5] or 0))]))
            _kinds = [k.strip() for k in os.environ.get("BL_LEFTOVER_KINDS", "tests,test processes,proof runner,designer checks").split(",")]
            _old = [c for c in _seen if float(c[4] or 0) > 24 * 60 and c[2] in _kinds]
            if _old: h.append('<p class="muted">Left over: ' + esc(", ".join(f"{c[2]} running for {mins(float(c[4]) * 60)}" for c in _old)) + ' (older than a day; likely processes that did not end).</p>')
        # verdict in plain words: how long it has been idle, and what waits
        streak = 0
        for x, g in reversed(gaps):
            if x["cpu"] < dash.IDLE_BELOW: streak += g
            else: break
        if r["down"] or r["cpu"] is None: v = "Not reachable: nothing can be started here."
        elif key == "this-pc": v = (f"Above the {100 - KEEP_FREE}% line: less than {KEEP_FREE}% is free." if r["cpu"] > 100 - KEEP_FREE else "Within its limit; tests run on the other machines, so idle here is expected.")
        elif streak >= 600 and live: v = f"Light load for {mins(streak)} with {len(live)} job(s) running: an agent job uses little CPU while it reads and thinks; the load rises when it runs tests or a proof. The CPU figure is a load average sampled every round, so it lags."
        elif streak >= 600 and nready: v = f"Idle for {mins(streak)} with {nready} actions ready to start."
        elif streak >= 600: v = f"Idle for {mins(streak)}; nothing is ready to start."
        elif r["cpu"] > dash.FULL_ABOVE: v = "Full: do not add work here."
        else: v = "In use."
        h.append(f'<p class="verdict"><b>{esc(v)}</b></p><p class="muted">Idle today: {hours(idle)} of {hours(tot)} sampled (under {dash.IDLE_BELOW}% CPU). {esc(verdicts.get(key, ""))}</p></div>')
        cards.append("".join(h))
    top = ('<div class="card"><h3>Utilisation today</h3>'
           + dash.table(["Machine", "Average CPU", "Hours busy", "Hours idle", "Jobs finished", "Free core-hours"], util, num=range(1, 6))
           + f'<p class="muted">Busy: samples at or above {dash.IDLE_BELOW}% CPU. Jobs finished: the "Finished today" list of the Jobs tab.</p></div>')
    return dict(html=top + f'<div class="cards">{"".join(cards)}</div>', n=len([1 for k, _ in dash.MACHINES if dash.usage.get(k)]))


AGCSS = """<style>
.f-cl{--f:#1f5fa8;--t:#e8f0fa}.f-ag{--f:#a3247a;--t:#fbe9f4}.f-gk{--f:#6d3fc4;--t:#f1ebfb}.f-as{--f:#96520a;--t:#fbf0df}.f-pl,.f-ot{--f:#5b6573;--t:#eef1f5}
.ag{border-collapse:collapse;width:100%;font-variant-numeric:tabular-nums}.ag td,.ag th{padding:5px 10px;border-bottom:1px solid #d5d9e0;text-align:left;white-space:nowrap}
.ag td.n,.ag th.n{text-align:right}.ag tr[data-fam]>td:first-child{box-shadow:inset 4px 0 var(--f)}
.ag .gh th{background:#f6f7f9;color:#5b6573;font-size:12.5px;font-weight:600;padding-top:9px}
.ac,.lb{display:inline-flex;align-items:center;gap:6px;background:var(--t,#fff);border:1px solid var(--f,#5b6573);border-radius:11px;padding:1px 9px 1px 2px;color:var(--f,#1d2530);font-weight:600;font-size:13px}
.ac i,.lb i{font-style:normal;font-size:11px;background:var(--f);color:#fff;border-radius:9px;padding:1px 5px}
.ag code{color:#5b6573;font-size:12.5px;display:inline-block;max-width:34ch;overflow:hidden;text-overflow:ellipsis;vertical-align:bottom;white-space:nowrap}
.ag tr.over>td{background:#fdf1ef}.ag .st{background:#a4281c;color:#fff;border-radius:9px;padding:0 7px;font-size:12px;font-weight:600}
.ag.stale{opacity:.6}.h2x{font-size:14px;font-weight:400}
.lg{display:flex;flex-wrap:wrap;gap:6px;align-items:center;margin:6px 0}.lb{cursor:pointer;min-height:28px;padding-left:9px}.lb.lall{--f:#1d2530}
.lb[aria-pressed=true]{background:var(--f,#1d2530);color:#fff}.lb[aria-pressed=true] i{background:#fff;color:var(--f)}
.lb:disabled{opacity:.5;cursor:default}.lb.od{--f:#a4281c;--t:#fff}.lb:focus-visible{outline:2px solid #1f5fa8;outline-offset:1px}
.lg .fb{flex:1 1 220px;min-width:0}
@media(pointer:coarse){.lb{min-height:36px}}
@media(max-width:1200px){.ag th:nth-child(4),.ag td:nth-child(4){display:none}.ag code{max-width:22ch}}
@media(max-width:860px){.ag thead{display:none}.ag,.ag tbody{display:block}.ag tr.gh{display:block}.ag tr.gh th{display:block}
 .ag tr[data-fam]{display:grid;grid-template-columns:auto 1fr auto;gap:2px 8px;padding:6px 6px 6px 10px;border-bottom:1px solid #d5d9e0;box-shadow:inset 4px 0 var(--f)}
 .ag tr.over{background:#fdf1ef}.ag tr[data-fam]>td{border:0;padding:0;box-shadow:none!important;white-space:normal;background:none!important;min-width:0}
 .ag td:nth-child(2){grid-column:2;grid-row:1}.ag td:nth-child(3){grid-column:3;grid-row:1;text-align:right}
 .ag td:nth-child(5){grid-column:1;grid-row:2;text-align:left}.ag td:nth-child(6){grid-column:2/-1;grid-row:2}
 .ag td:nth-child(2) code{max-width:22ch}.lb .ln{display:none}}
</style>"""

# ================================================================ Jobs
def reg_title(am, i):
    """Title of an issue only when it is a register action's; issues filed by a job show no text."""
    t = i.get("title", "")
    return am.esc(am.cut(t, 100)) if re.match(r"A\d+:", t) else '<span class="muted">(filed by a job, no action number)</span>'

def jobs_tab(am, dash, D, F):
    esc = am.esc; now = dash.NOW; ids = {a["id"] for a in D["actions"]}
    def al(x):
        parts = sorted(am.stagerule.action_ids(x), key=am.stagerule.anum) if x else []
        if parts: return "/".join(f'<a href="#{esc(p)}" class="jl">{esc(p)}</a>' if p in ids else esc(p) for p in parts)
        return esc(x) or "-"
    rp = dash.p("running.tsv")
    age = (now - datetime.fromtimestamp(os.path.getmtime(rp))).total_seconds() if os.path.exists(rp) else None
    stale = age is None or age > STALE_LIST_MIN * 60
    PC2 = getattr(dash.C, "PC2", "") if hasattr(dash, "C") else ""
    famkey = {"grok": "gk", "astra": "as", "codex": "as", "opus": "cl", "claude": "cl", "agy": "ag", "agys": "ag"}
    if PC2: famkey.setdefault(PC2, "cl")
    _fn = {"claude": "cl", "antigravity": "ag", "grok": "gk", "astra": "as", "pipeline": "pl", "other": "ot"}
    famkey.update({k: _fn.get(v.lower(), v.lower()) for k, v in am._pairs(os.environ.get("BL_AGENT_FAMILIES"), ",").items()})   # optional override key=Family
    def family(kind, model, job=""):
        if re.match(r"(cut|heavy|prove):", job): return "pl"
        if kind in ("agy", "agys"): return "ag"
        if kind == PC2 and re.search(r"neon", model or "", re.I): return "ag"
        return famkey.get(kind, "ot")
    def where(m): return {"this-pc": "this PC", "server": "server"}.get(m, "second PC" if m and m == PC2 else (m or "-"))
    def clean(n): return re.sub(r"\s*\([^)]*\)|\s+on the .*$", "", n).strip() or n
    def stime(d, raw):
        if not d: return esc(raw or "-")
        return ("~" if re.match(r"\s*(c|~)", raw or "") else "") + (f"{d:%H:%M}" if d.date() == now.date() else f"{d.day} {d:%b %H:%M}")
    rows = []
    def add(kind, job, mach, act, raw, model, j):
        st = dash.pdt(re.sub(r"^\s*(c\s+|~)", "", raw or "").strip()); f = family(kind, model, job)
        if f == "pl":
            name = "Proof" if job.startswith("prove:") else "Build"; jobt = esc(re.sub(r"^(cut|heavy):", "", job))
        else:
            name = "Antigravity Neon" if f == "ag" and re.search("neon", model or "", re.I) else clean(am.AGENT.get(kind, kind) if kind else "Unknown starter")
            jobt = (al(act) + " " if (act and am.stagerule.action_ids(act) & ids) else "") + f'<code title="{esc(job)}">{esc(job)}</code>'
        state, fin, att = "", '<span class="muted">no estimate</span>', 0
        if stale: fin = '<span class="muted">unknown</span>'
        elif j and st and f != "pl":
            t, m, left, how = am.ETA.pieces(kind, am._SIZE.get(j[3], ("",))[0], st, now)
            et = f"{t:%H:%M}" if t.date() == now.date() else f"{t.day} {t:%b %H:%M}"
            if left >= 0: fin = f'<span title="{esc(how)}"><b>~{et}</b> <span class="muted">in {esc(mins(left * 60))}</span></span>'
            else:
                over = esc(mins(-left * 60)) + " over"
                if (now - st).total_seconds() / 60 >= 1.5 * m: state, att = "overdue", -left
                fin = f'<span title="{esc(how)}">' + ('<span class="st">Overdue</span> ' if state else "") + f'<b>{over}</b> <span class="muted">(est. {et})</span></span>'
        el = (now - st).total_seconds() if st else None
        rows.append(dict(f=f, state=state, att=att, st=st or now, html=
            f'<tr class="f-{f}{" over" if state else ""}" data-fam="{f}" data-state="{state}">'
            f'<td aria-label="Agent"><span class="ac" title="{esc(FAMN[f])} family, builder {esc(kind or "-")}"><i>{TAG[f]}</i>{esc(name)}</span></td>'
            f'<td aria-label="Working on">{jobt}</td><td aria-label="Machine" title="{esc(mach)}">{esc(where(mach))}</td>'
            f'<td aria-label="Started">{stime(st, raw)}</td>'
            + (f'<td class="n" aria-label="Running" title="started {stime(st, raw)}">{esc(mins(el))}</td>' if el is not None else '<td class="n" aria-label="Running" title="start time not recorded">-</td>')
            + f'<td aria-label="Finish">{fin}</td></tr>'))
    FAMN = {"cl": "Claude", "ag": "Antigravity", "gk": "Grok", "as": "Astra", "pl": "Pipeline", "ot": "Other"}
    TAG = {"cl": "CL", "ag": "AG", "gk": "GK", "as": "AS", "pl": "PL", "ot": "?"}
    seen = set()
    for c in dash.live:
        j = dash.jobrow(c[2]); pk = re.match(r"(" + "|".join(sorted(am.AGENT, key=len, reverse=True) or ["-"]) + r")-(.+)$", c[2])   # builder kinds from BL_AGENT_NAMES
        if not j and pk: j = dash.jobrow(pk[2])   # running names carry the builder in front (opus-a147-..., agy-r3-...)
        act = (j[4] if j else "") or c[4]; kind = j[2] if j else (pk[1] if pk else "")
        add(kind, c[2], c[1], act if am.stagerule.action_ids(act) else "", c[3], (j[7] if j and len(j) > 7 else "") + " " + c[2], j); seen.add(c[2])
    # jobs the records say are running but no machine listing shows (Antigravity on this PC, second-PC jobs): listed too
    for jr in dash.jobs_rows:
        if len(jr) < 8 or jr[7].strip() not in ("running", "started"): continue
        nm = jr[3] if jr[2] == PC2 else f"{jr[2]}-{jr[3]}"
        if nm in seen or jr[3] in seen: continue
        add(jr[2], nm, jr[1], jr[4] if am.stagerule.action_ids(jr[4]) else "", jr[0].strip(), " ".join(jr[5:]) + " " + nm, jr)
    order = ["cl", "ag", "gk", "as", "ot"]
    ag = sorted([r for r in rows if r["f"] != "pl"], key=lambda r: (0 if r["state"] else 1, -r["att"], order.index(r["f"]), r["st"]))
    pl = sorted([r for r in rows if r["f"] == "pl"], key=lambda r: r["st"])
    run = rows
    cnt = {k: sum(1 for r in rows if r["f"] == k) for k in FAMN}
    nod = sum(1 for r in rows if r["state"])
    h = []
    plx = f' <span class="muted h2x">+ {len(pl)} pipeline run{"s" if len(pl) != 1 else ""}</span>' if pl else ""
    if stale:
        h.append(f'<h2>Last seen running ({len(ag)}){plx}</h2><p class="bad">The list of running jobs is {mins(age) + " old" if age is not None else "missing"}: these may have ended.</p>')
    else: h.append(f'<h2>Agents working now ({len(ag)}){plx}</h2><p class="muted">Seen on the machines {mins(age)} ago.</p>')
    def lb(k, label, n, cls): return (f'<button type="button" class="lb {cls}" data-f="{k}" aria-pressed="false" aria-label="{esc(label)} {n}"'
                                      + (" disabled" if not n else "") + f'>{"<i>" + TAG[k] + "</i>" if k in TAG else ""}<span class="ln">{esc(label)}</span> <b>{n}</b></button>')
    leg = ('<div class="lg" role="group" aria-label="Filter by agent"><button type="button" class="lb lall" data-f="all" aria-pressed="true">All <b>' + str(len(rows)) + '</b></button>'
           + "".join(lb(k, FAMN[k], cnt[k], "f-" + k) for k in ["cl", "ag", "gk", "as", "pl"])
           + (lb("ot", "Other", cnt["ot"], "f-ot") if cnt["ot"] else "")
           + f'<button type="button" class="lb od" data-f="od" aria-pressed="false" aria-label="Overdue {nod}"' + ("" if nod else " disabled") + f'>Overdue <b>{nod}</b></button>'
           + '<input class="fb" id="rf" type="search" placeholder="Search agent, job, machine, action" aria-label="Search running agents"> <span class="muted" id="rn"></span></div>')
    def grp(title, rs): return f'<tbody><tr class="gh"><th colspan="6" scope="rowgroup">{title} ({len(rs)})</th></tr>' + "".join(r["html"] for r in rs) + "</tbody>" if rs else ""
    tab = ('<table class="ag' + (' stale' if stale else '') + '"><thead><tr><th scope="col">Agent</th><th scope="col">Working on</th><th scope="col">Machine</th><th scope="col">Started</th>'
           '<th scope="col" class="n">Running</th><th scope="col">Finish</th></tr></thead>' + grp("Agents", ag) + grp("Build pipeline and proofs", pl) + '</table>'
           '<p class="muted" id="rnone" hidden>No running job matches. <a href="#jobs" class="rclr">Clear filters</a></p>')
    h.append(AGCSS + leg + '<div id="runtab">' + tab + '</div>' if run else
             empty("No job is running. A job started with job.sh appears here with its machine, action and how long it has run."))
    fin = []
    for f in finished_today(dash):
        ex = re.match(r"exit (\d+)", f["exit"])
        res = (('<span class="res ok">exit 0</span>' if ex[1] == "0" else f'<span class="res no">exit {esc(ex[1])}</span>') if ex else esc(am.cut(f["exit"], 30))) if f["exit"] else "ended (not collected in the log kept)"
        fin.append([esc(f["t"].strftime("%H:%M")) if f["t"] else f'<span class="muted">started {f["start"]:%H:%M}</span>', esc(f["job"]), esc(f["machine"] or "-"), al(f["action"]),
                    res, esc(mins(f["took"])) if f["took"] is not None else "-", esc(am.cut(f["branch"], 70)) or "-", f["pushed"] or "-"])
    h.append(f"<h2>Finished today ({len(fin)})</h2>")
    h.append(dash.table(["Ended", "Job", "Machine", "Action", "Result", "How long", "Branch@commit", "On GitHub"], fin) if fin else
             empty("No job has finished today. Each finished job appears here with its machine, action, exit result and how long it took."))
    cl = [r for _, r in dash.claimed]
    h.append(f"<h2>Claims with no live job ({len(cl)})</h2>")
    h.append(dash.table(["Action", "Claimed by", "Since"], [r[:3] for r in cl]) if cl else
             empty("None, as it should be. An action marked in progress in the tracker with no job running for it appears here with who claimed it and since when."))
    pri = sorted(dash.ready, key=lambda i: (i.get("priority", 9), i.get("title", "")))
    h.append(f'<details><summary>Ready to start ({len(pri)})</summary>'
             + (dash.table(["Id", "Priority", "Action"], [[esc(i.get("id")), esc(i.get("priority", "")), reg_title(am, i)] for i in pri], num=(1,)) if pri else
                empty("Nothing is ready: actions with no open dependency appear here."))
             + f'<p>To start one:</p><p><code>{dash.cmd}</code></p></details>')
    h.append(f'<h2>All recorded jobs ({F["njobs"]})</h2>'
             '<p><input class="fb" id="jf" type="search" placeholder="Filter jobs (machine, name, action, state)" aria-label="Filter jobs"> <span class="muted" id="jn"></span></p>'
             f'<div class="scroll"><table><tr><th>Started</th><th>Machine</th><th>Job</th><th>Action</th><th>State</th></tr>{F["jrows"]}</table></div>'
             '<p><button id="jall" type="button"></button></p>')
    return dict(html="".join(h), n=len(run))

# ================================================================ Health
def want(status):   # the rule of reconcile.py report, applied to the snapshot (reconcile.py itself calls the tracker)
    s = status.lower()
    if s.startswith(("done", "dropped")): return "closed"
    if s.startswith("waiting on owner"): return "blocked"
    if s.startswith(("not started", "not checked")): return "open"
    return "in_progress"

REG_STAGE_ALL = ("stage-asked", "stage-designed", "stage-building", "stage-worked-on", "stage-built")
REG_STAGE = [("not started", ("stage-asked", "stage-designed")), ("open", ("stage-asked", "stage-designed")),
             ("building", ("stage-building",)), ("in check", ("stage-built", "stage-worked-on", "stage-building"))]

def health_tab(am, dash, D, F):
    esc = am.esc; now = dash.NOW; problems = 0
    h = []
    # the loop and each machine
    rows = []
    lm = dash.log_mtime
    rows.append(["This PC (the tracker)", esc(am.tf(lm)) if lm else "never", esc(mins((now - lm).total_seconds()) + " ago") if lm else "-",
                 '<span class="res ok">loop alive</span>' if dash.loop_alive else '<span class="res no">loop NOT running</span>'])
    problems += 0 if dash.loop_alive else 1
    for m, label in dash.MACHINES[1:]:
        down = os.path.exists(dash.p(".down-" + m)); nm = dash.p(".names-" + m)
        t = datetime.fromtimestamp(os.path.getmtime(nm)) if os.path.exists(nm) else None
        old = t is None or (now - t).total_seconds() > 600
        problems += 1 if (down or old) else 0
        rows.append([esc(label), esc(am.tf(t)) if t else "never", esc(mins((now - t).total_seconds()) + " ago") if t else "-",
                     '<span class="res no">not reachable at the last round</span>' if down else ('<span class="res no">no sync for over 10 min</span>' if old else '<span class="res ok">in step</span>')])
    h.append('<div class="card"><h3>Last sync per machine</h3>' + dash.table(["Machine", "Last sync", "Age", "State"], rows) + "</div>")
    # requests
    last = None
    for t, l in dash.stamped:
        m = re.search(r"tracker link [\w+]+: (\d+) request\(s\), (\d+) applied, (\d+) waiting", l)
        if m: last = (t, m)
    bad = []
    cutoff = now - timedelta(hours=dash.RECENT_HOURS)
    for t, l in dash.stamped:
        if not re.search(r"FAILED|GAVE UP|REFUSED|not reachable", l) or (t is not None and t < cutoff): continue
        if re.match(r"\S+\.json OK by ", l) or l.startswith("COLLECTED "): continue   # the word is in a job's own text, not a verdict
        m = re.match(r"(\S+\.json) (\S+(?: \S+)?) by ([\w./-]+):", l)   # a request line: keep who and the verdict, not its text
        bad.append([esc(t.strftime("%H:%M") if t else "?"), esc(f"request {m[1]}: {m[2]}, from {m[3]}") if m else esc(am.cut(l, 140))])
    problems += len(bad)
    rq = (f'<p>Last round ({esc(am.tf(last[0])) if last[0] else "time unknown"}): <b>{last[1][1]}</b> request(s) fetched, <b>{last[1][2]}</b> applied, '
          f'<b class="{"bad" if int(last[1][3]) else ""}">{last[1][3]}</b> waiting.</p>') if last else empty("No sync round in the log yet: the number of requests fetched, applied and waiting appears here.")
    h.append(f'<div class="card"><h3>Requests from the other machines</h3>{rq}<h4>Refused, failed or unreachable in the last {dash.RECENT_HOURS} hours ({len(bad)})</h4>'
             + (dash.table(["Time", "What"], bad) if bad else empty("None. A request the tracker refused, a failed push or a machine that did not answer appears here.")) + "</div>")
    # register against the tracker snapshot
    T = {}
    for i in sorted(dash.issues, key=lambda i: i.get("created_at", ""), reverse=True):
        k = re.match(r"(A\d+):", i.get("title", ""))
        if k: T[k[1]] = i
    diff = []
    reg = {a["id"]: a for a in D["actions"]}
    for aid, a in sorted(reg.items(), key=lambda x: int(x[0][1:])):
        i = T.get(aid); w = want(a["status"])
        if not i: diff.append([esc(aid), "not in the tracker", esc(am.cut(a["status"], 60))])
        elif i.get("status") != w and not (w == "in_progress" and i.get("status") == "open"):
            diff.append([esc(aid), esc(f'{i.get("status")} ({i.get("assignee") or "-"})'), esc(am.cut(a["status"], 60))])
    known = set(reg) | {d["id"] for d in D["dropped"]}
    for aid in sorted(set(T) - known, key=lambda x: int(x[1:])): diff.append([esc(aid), esc(T[aid].get("status")), "not in the register"])
    # the register's status words against the stage stage.py wrote (report only: the register is the owner's record).
    # Only definite contradictions: "In progress", "Partial" and the like claim no stage.
    for aid, a in sorted(reg.items(), key=lambda x: int(x[0][1:])):
        if a.get("kind") != "open": continue
        i = am.TRACK.get(aid) or {}; lab = [l for l in (i.get("labels") or []) if l in REG_STAGE_ALL]
        if len(lab) != 1: continue
        s = a["status"].lower()
        for word, ok in REG_STAGE:
            if s.startswith(word) and lab[0] not in ok:
                # actions marked "In check" from pre-tracker sweeps (no jobs.tsv row yet) legitimately have stage-asked/designed
                if word == "in check" and lab[0] in ("stage-asked", "stage-designed") and not a.get("jobs"): break
                diff.append([esc(aid), esc(f'stage {lab[0][6:]}' + (f' ({i.get("assignee")})' if i.get("status") == "in_progress" and i.get("assignee") else "")),
                             esc("register status text disagrees with tracker stage: " + am.cut(a["status"], 60))]); break
    for m in getattr(am, "MISMATCH", []): diff.append([esc(m.split(":")[0]), "stage-worked-on", esc(m.split(": ", 1)[1])])
    for b in sorted(F.get("_allpubs", []))[-2:]:   # a published build with nothing on file saying what went in
        if b not in D.get("inb", {}): diff.append([esc(f"build {b}"), "published", esc(f"published build {b} has no merged lines in the land-queue done file")])
    cut7 = (now - timedelta(days=7)).strftime("%Y-%m-%d")
    uncol = [c[3] for c in dash.jobs_rows if len(c) >= 8 and c[0][:10] >= cut7 and c[7].strip() == "ended" and c[1].strip() != "this-pc" and c[3] not in dash.cn and f"{c[2].strip()}-{c[3]}" not in dash.cn]
    if uncol:
        diff.append(["collect", f"{len(uncol)} missing", esc("ended job(s) from the last 7 days not collected: " + ", ".join(uncol[:8]) + ("..." if len(uncol) > 8 else ""))])
    try:
        import landqueue
        for o in landqueue.orphan_branches(data_dir=dash.DATA):
            diff.append([esc(o["job"]), "finished branch not queued", esc(f"{o['branch']}@{o['sha']} is not in land-queue or published")])
    except Exception:
        pass
    # selfcheck.txt findings (start refusals, plan/published/build-label/overlap/gate/register/alerts)
    sc_rows = []
    sc_lines = dash.read(dash.p("selfcheck.txt")).splitlines()
    for sl in sc_lines[1:]:
        sl = sl.strip()
        if not sl or sl == "OK" or sl.startswith(("orphan:", "collect:", "unclaimed:")): continue
        kind, _, detail = sl.partition(":")
        sc_rows.append([esc(kind.strip()), esc(detail.strip() or sl)])
    unclaimed = []
    try:
        import find_work
        unclaimed = find_work.find_unclaimed(data_dir=dash.DATA, actions=D["actions"])
    except Exception:
        pass
    problems += len(diff) + len(sc_rows) + (1 if unclaimed else 0)
    # the stage updater (scripts/stage.py, every sync round)
    try:
        with open(dash.p("stage-last.json"), encoding="utf-8") as f: S = json.load(f)
        sat = datetime.strptime(S["at"], "%Y-%m-%d %H:%M:%S")
    except (OSError, ValueError, KeyError): S = None
    if S:
        late = (now - sat).total_seconds() > 600
        bad_s = late or S.get("failed") or S.get("skipped")
        problems += 1 if bad_s else 0
        sline = (f'<p>Stage updater: last run <b>{esc(am.tf(sat))}</b> ({esc(mins((now - sat).total_seconds()))} ago), <b>{S.get("changes", 0)}</b> change(s), '
                 f'<b class="{"bad" if S.get("waiting") else ""}">{S.get("waiting") if S.get("waiting") is not None else "?"}</b> waiting'
                 + (f', <b class="bad">{S["failed"]} failed</b>' if S.get("failed") else "") + f', {S.get("seconds", "?")} s'
                 + (f'; <span class="bad">{esc(S["skipped"])}</span>' if S.get("skipped") else "") + (' <span class="bad">(older than 10 min)</span>' if late else "") + '</p>')
    else:
        problems += 1
        sline = '<p class="bad">Stage updater: no run recorded (stage-last.json missing in the data folder).</p>'
    h.append('<div class="card"><h3>Stage updater</h3>' + sline + '<p class="muted">stage.py writes each open action\'s stage into the tracker (one stage-* label, '
             'in progress while a job holds it, a note on each change); the Actions tab only shows what the tracker holds.</p></div>')
    snap = dash.p("snapshot", "issues.json")
    sage = mins((now - datetime.fromtimestamp(os.path.getmtime(snap))).total_seconds()) + " old" if os.path.exists(snap) else "missing"
    h.append(f'<div class="card"><h3>Self-check findings ({len(sc_rows)})</h3><p class="muted">From selfcheck.txt (start refusals, build plan, labels, overlaps, gates, register behind evidence).</p>'
             + (dash.table(["Check", "Finding"], sc_rows) if sc_rows else empty("None: selfcheck.py reported OK.")) + "</div>")
    uc_rows = [[f'<a href="#{esc(a["id"])}" class="jl">{esc(a["id"])}</a>', esc(am.cut(a.get("request", ""), 70)),
                esc(am.cut(a.get("status", ""), 60)), esc(a.get("when", "") or "-")] for a in unclaimed]
    h.append(f'<div class="card"><h3>Open work nobody is on ({len(unclaimed)})</h3><p class="muted">Open register actions with no queued brief, no running job and no active land-queue line.</p>'
             + (dash.table(["Action", "Title", "Status", "Target"], uc_rows) if uc_rows else empty("None: every open action has a brief, a running job, or a land-queue line.")) + "</div>")
    h.append(f'<div class="card"><h3>Register and tracker disagree ({len(diff)})</h3><p class="muted">The action register against the tracker snapshot ({esc(sage)}, {len(dash.issues)} issues), by the rule of reconcile.py report.</p>'
             + (dash.table(["Action", "Tracker", "Register"], diff) if diff else empty("None: every action has the same state in both. A difference appears here with both states.")) + "</div>")
    loose = [i for i in dash.issues if i.get("status") != "closed" and not re.match(r"A\d+:", i.get("title", ""))]
    h.append(f'<div class="card"><h3>Issues with no action number ({len(loose)})</h3>'
             + (dash.table(["Id", "Status", "Filed by", "Claimed by"], [[esc(i.get("id")), esc(i.get("status")), esc(i.get("created_by") or "-"), esc(i.get("assignee") or "-")] for i in loose])
                if loose else empty("None. An issue a job filed that has no action number yet appears here.")) + "</div>")
    h.append('<div class="card"><h3>Slowest tracker call in the last round</h3>' + empty("Not recorded: the sync loop does not time its calls yet. The slowest call and its seconds will appear here.") + "</div>")
    notes = []
    for i in dash.issues:
        for c in i.get("comments") or []: notes.append((c.get("created_at", ""), i, c))
    notes.sort(key=lambda x: x[0], reverse=True)
    nr = []
    for ts, i, c in notes[:15]:
        u = dash.utc_local(ts); k = re.match(r"A\d+", i.get("title", ""))
        nr.append([esc(u.strftime("%d %b %H:%M") if u else ts), esc(k[0] if k else i.get("id")), esc(c.get("author", ""))])
    h.append('<div class="card"><h3>Newest tracker notes</h3>' + (dash.table(["Time", "On", "By"], nr) if nr else empty("No notes in the snapshot. The 15 newest notes appear here: when, on which action, by which job.")) + "</div>")
    h.append(f'<div class="card"><h3>Checks on the data</h3>{F["why_err"]}<h4>Register rows that could not be read</h4><ul>{F["unp"]}</ul>'
             f'<h4>Register rows that were repaired while reading</h4><ul>{F["rep"]}</ul>'
             f'<h4>Open actions with no "why" yet ({F["nnowhy"]})</h4><p class="muted">Add them to action-why.json in the data folder; this page never overwrites an entry.</p><p>{F["nowhy"]}</p></div>')
    return dict(html='<div class="hgrid">' + "".join(h) + "</div>", n=problems)

# ================================================================ page
CSS = """
body{overflow-x:hidden}main{padding-top:8px}
header.top{position:sticky;top:0;z-index:10;background:#fff;border-bottom:1px solid #d5d9e0;padding:6px 16px 0}
.hrow .push{margin-left:auto}.qbtn{font-weight:600;white-space:nowrap}.qbtn.red{background:#a4281c;border-color:#a4281c;color:#fff}
.h1row{display:grid;grid-template-columns:auto minmax(0,1fr) auto auto;gap:4px 20px;align-items:center;max-width:1880px;margin:0 auto}
.ttl{font-size:15px;color:#5b6573;text-decoration:none;white-space:nowrap}
.build{display:grid;grid-template-columns:auto 140px auto 1fr;gap:2px 10px;align-items:center;min-width:0;color:#1d2530;text-decoration:none;white-space:nowrap}
.build .sub{grid-column:1/-1;font-size:13px;color:#5b6573;overflow:hidden;text-overflow:ellipsis}.build .sub b{color:#1d2530;font-variant-numeric:tabular-nums}.build .v{font-size:13px;font-variant-numeric:tabular-nums}
.build .late{color:#a4281c;font-weight:600;font-size:13px}
.pill{display:inline-block;border:1px solid #5b6573;border-radius:11px;padding:1px 10px;font-weight:600;white-space:nowrap;text-decoration:none;color:#5b6573}
.build .pill{font-size:17px}.pill.cut{background:#0e7c86;border-color:#0e7c86;color:#fff}.pill.line{border-color:#0e7c86;color:#0e7c86}
.pill.fail{background:#a4281c;border-color:#a4281c;color:#fff}.pill.bad{border-color:#a4281c;color:#a4281c;font-size:13px}
.build .track i{background:#0e7c86}.needs{display:flex;gap:8px;align-items:center;white-space:nowrap}
.fresh{font-size:12.5px;color:#5b6573;text-align:right;white-space:nowrap;line-height:1.25}.fresh .bad{color:#a4281c;font-weight:600}
.h2row{display:flex;gap:6px;align-items:center;max-width:1880px;margin:4px auto 0;font-size:13px;white-space:nowrap;overflow:hidden}
.h2row .lbl{color:#5b6573;text-decoration:none;margin-right:4px}.h2row .ready{margin-left:auto;color:#5b6573;text-decoration:none}
.h2row .c2,.h2row .narrow{display:none}.h2row .c3,.h2row .c2{gap:6px}.h2row .c3{display:flex}
.chip{background:#eef1f5;border:1px solid #d5d9e0;border-radius:11px;padding:1px 9px;color:#1d2530;text-decoration:none;flex:none}
.chip i{font-style:normal;color:#5b6573;display:inline-block;max-width:14ch;overflow:hidden;text-overflow:ellipsis;vertical-align:bottom}
.chip.more{background:none;color:#1f5fa8;font-weight:600}
.h1row a:focus-visible,.h2row a:focus-visible{outline:2px solid #1f5fa8;outline-offset:1px}
header.top.stale{border-top:3px solid #a4281c}header.top.stale .build{opacity:.55}
@media(max-width:1200px){.ttl .w,.h2row .ready{display:none}.h2row .c3{display:none}.h2row .c2{display:flex}}
@media(max-width:860px){.h1row{grid-template-columns:minmax(0,1fr) auto}.ttl,.build .track,.h2row .c2,.h2row .c3,.h2row .lbl,.h2row .ready{display:none}.h2row .lbl.narrow{display:inline}.fresh{grid-column:1/-1;text-align:left}.fresh br{display:none}.build{grid-template-columns:auto auto 1fr}}
.tabs{display:flex;gap:0;margin:4px auto 0;max-width:1880px;white-space:nowrap;border-bottom:1px solid #edf0f3}
.tabs button{border:none;border-bottom:1.5px solid transparent;border-radius:0;background:none;padding:3px 10px 3px;margin-bottom:-1px;font-size:12px;font-weight:400;color:#7d8692;box-shadow:none}
.tabs button:hover{color:#1d2530}.tabs button[aria-selected=true]{color:#2a323d;border-bottom-color:ACCENT}.tabs button:focus{outline:none}.tabs button:focus-visible{outline:1px solid ACCENT;outline-offset:-3px}
.tabs .n{font-size:10.5px;font-weight:400;background:none;color:#a9b1bb;border-radius:0;padding:0;margin-left:5px;font-variant-numeric:tabular-nums}
section[role=tabpanel]>h2:first-child{margin-top:8px}#questions{scroll-margin-top:calc(var(--hh,110px) + 8px)}
.band{height:calc(100vh - var(--hh,110px) - 20px)}
.fbar{display:flex;gap:8px;align-items:center;white-space:nowrap;margin:4px 0 6px}.fbar .filt{margin:0;overflow:hidden;text-overflow:ellipsis}
.fmodes{display:inline-flex;margin-left:auto;padding-left:10px;border-left:1px solid #d5d9e0}.fmode{font-size:13px;border-radius:0;white-space:nowrap}.fmode:first-child{border-radius:12px 0 0 12px}.fmode:last-child{border-radius:0 12px 12px 0;margin-left:-1px}
.fmode[aria-pressed=true]{background:ACCENT;border-color:ACCENT;color:#fff}.segs i.hollow{background:#fff;border:1.5px solid #a15c00;box-sizing:border-box}.pendc{color:#a15c00;font-weight:600}.drow .eta{color:#5b6573}
.fchip{font-size:13px;border-radius:12px;padding:1px 10px}.fchip[aria-pressed=true]{background:ACCENT;border-color:ACCENT;color:#fff}
.cards{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:12px;margin-top:12px}.bgrid{grid-template-columns:repeat(auto-fill,minmax(380px,1fr))}
.hgrid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:12px}.hgrid .card{margin:0}
.card{border:1px solid #d5d9e0;border-radius:6px;padding:10px 12px;background:#fbfbfc;min-width:0;box-sizing:border-box}.card h3{margin:0 0 6px}.card>h4{margin-top:12px}
.scroll{overflow-x:auto;max-width:100%}.card .scroll{background:#fff;max-height:420px;overflow-y:auto}.bgrid{margin-top:0}.card .scroll td,.card .scroll th{white-space:nowrap}
td.n,th.n{text-align:right;font-variant-numeric:tabular-nums}.empty{font-style:italic}
.meter{display:grid;grid-template-columns:76px 1fr 46px;gap:8px;align-items:center;margin:5px 0;font-size:13.5px}.meter b{text-align:right;font-variant-numeric:tabular-nums}
.track{position:relative;height:12px;background:#e3e6eb;border-radius:3px}.track i{position:absolute;left:0;top:0;bottom:0;border-radius:3px;background:ACCENT}
.track u{position:absolute;top:-3px;bottom:-3px;width:2px;background:#a4281c}
.chart svg{width:100%;height:auto;display:block}.chart text{font-size:10px;fill:#5b6573}.verdict{margin-top:10px}
.res{display:inline-block;font-size:12.5px;border:1px solid #c5cad3;border-radius:9px;padding:0 8px;margin:1px 4px 1px 0;white-space:nowrap;color:#5b6573}
.res.ok{border-color:#1b6b3a;color:#1b6b3a}.res.no{border-color:#a4281c;color:#a4281c;font-weight:600}
.bcard .st{font-size:12px;font-weight:600;color:#5b6573;margin-left:6px}.bcard .st-published{color:#1b6b3a}.bcard .st-being-cut,.bcard .st-cut-finished,.bcard .st-line-ready{color:#0e7c86}.bcard .st-cut-failed{color:#a4281c}
.bcard dl.meta{grid-template-columns:120px 1fr}.bcard dl.what dd{overflow-wrap:anywhere}
@media(max-width:1000px){.cards,.hgrid{grid-template-columns:1fr}}@media (max-width:860px),(pointer:coarse) and (max-width:1200px){body{font-size:14px;overflow-x:hidden}.top{padding:6px 8px 0}.tabs{overflow-x:auto;-webkit-overflow-scrolling:touch}.band{display:block;height:auto;min-height:0;border:none;background:none}.band>.left{overflow:visible;border:none;padding:0}.band>.right,.band>svg.links,svg.links{display:none}.gh{margin-left:0;margin-right:0}.fbar{flex-wrap:wrap;white-space:normal}.fmodes{margin-left:0}.l1{white-space:normal}.l2{flex-wrap:wrap;gap:4px 8px}.who{width:auto;max-width:none}.arow{padding:8px 4px}.eta{white-space:normal}.qgrid{grid-template-columns:1fr}.qcard textarea{width:100%;box-sizing:border-box}.cards,.hgrid{grid-template-columns:1fr}table{display:block;overflow-x:auto;max-width:100%}main,.wrap{padding-left:6px;padding-right:6px}button,.qopt{min-height:36px}}
""".replace("ACCENT", ACCENT)

JS = r"""
// tabs: the chosen tab is the URL hash; #A<n> opens an action's detail, #questions jumps to the questions
const TABS=[...document.querySelectorAll('.tabs [role=tab]')],TN=TABS.map(t=>t.dataset.tab),TOP=document.querySelector('header.top');
function hh(){document.documentElement.style.setProperty('--hh',TOP.offsetHeight+'px')}
function show(name,focus,top){window.blTab=name;try{sessionStorage.setItem('blTab',name)}catch(e){}
 TABS.forEach(t=>{const on=t.dataset.tab===name;t.setAttribute('aria-selected',on?'true':'false');t.tabIndex=on?0:-1;document.getElementById('tab-'+t.dataset.tab).hidden=!on;if(on&&focus)t.focus()});
 if(top)window.scrollTo(0,0);if(name==='actions')req()}
function go(name,focus){(function(u){try{history.replaceState(null,'',u)}catch(e){}})('#'+name);show(name,focus,true)}
function route(){const h=decodeURIComponent(location.hash.slice(1));let keep=null;try{keep=sessionStorage.getItem('blTab')}catch(e){}
 if(TN.includes(h))show(h);
 else if(h==='actions/completed'){show('actions');setMode('done',false)}
 else if(h==='questions'){show('actions');document.getElementById('questions').scrollIntoView()}
 else if(/^[AD]\d+$/.test(h)){if(!window.blTab)show(TN.includes(keep)?keep:'actions');openD(h,false)}
 else show('actions')}
TABS.forEach(t=>t.addEventListener('click',()=>go(t.dataset.tab)));
document.addEventListener('keydown',e=>{if(e.altKey||e.ctrlKey||e.metaKey||e.shiftKey)return;
 if(!['ArrowLeft','ArrowRight','Home','End'].includes(e.key))return;const el=e.target;
 const inTabs=el.closest&&el.closest('.tabs');if(!inTabs&&(e.key==='Home'||e.key==='End'))return;
 if(el.matches&&el.matches('input,textarea,select,[contenteditable]'))return;if(panel.classList.contains('open'))return;
 const i=TN.indexOf(window.blTab),n=TN.length;const j=e.key==='ArrowLeft'?(i+n-1)%n:e.key==='ArrowRight'?(i+1)%n:e.key==='Home'?0:n-1;
 e.preventDefault();go(TN[j],!!inTabs)});
document.getElementById('qbtn').addEventListener('click',()=>{(function(u){try{history.replaceState(null,'',u)}catch(e){}})('#questions');show('actions');document.getElementById('questions').scrollIntoView()});
const AGE=document.getElementById('age'),READ=+AGE.dataset.t;
function age(){const m=Math.floor((Date.now()-READ)/60000);AGE.textContent=m<1?'just now':m<60?m+' min ago':Math.floor(m/60)+' h '+(m%60)+' min ago';AGE.className=m>10?'bad':'';if(m>10)AGE.textContent+=' · stale';
 const st=m>30;if(st!==TOP.classList.contains('stale')){TOP.classList.toggle('stale',st);const p=TOP.querySelector('.build .pill');if(p)p.textContent=st?'Last known: '+p.textContent:p.textContent.replace(/^Last known: /,'')}}
age();setInterval(age,20000);hh();window.addEventListener('resize',()=>{hh();req()});
route();window.addEventListener('hashchange',route);
// the page file is rewritten every sync round (3 min): reload it then, unless someone is typing an answer
setInterval(()=>{const a=document.activeElement;if(a&&/^(TEXTAREA|INPUT)$/.test(a.tagName))return;if([...document.querySelectorAll('.qcard textarea')].some(t=>t.value.trim()))return;location.reload()},200000);
"""

PAGE = """<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta http-equiv="refresh" content="180"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{project} tracker: actions, builds, machines</title><style>{css}</style></head><body>
<header class="top"><div class="h1row" role="status" aria-live="off">
<a class="ttl" href="#actions">{project}<span class="w"> tracker</span></a>{build_html}
<span class="needs"><button type="button" id="qbtn" class="qbtn{qred}" title="Jump to the questions at the top of the Actions tab">{qtext}</button>{probs}</span>
<span class="fresh">Data {gen}<br><span id="age" data-t="{epoch}"></span></span></div>
<div class="h2row">{work_html}<a class="ready" href="#actions">{nready} ready to start</a></div>
<div class="tabs" role="tablist" aria-label="Sections">{tabbar}</div></header>
<main>{panels}</main>
<aside id="panel" role="dialog" aria-modal="false" aria-labelledby="dp-title"><button class="x" type="button" aria-label="Close">&times;</button><div id="pbody"></div></aside>
{templates}
<script>{js}</script></body></html>"""

REDIRECT = """<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=actions-map.html#machines">
<title>Machines and jobs</title><script>location.replace('actions-map.html#machines')</script></head>
<body><p>Machines and jobs are now tabs of one page: <a href="actions-map.html#machines">open it</a>.</p></body></html>"""

def build(am, D, F):
    """am: the actions-map module (already loaded); D: its parsed data; F: its page blocks. Returns the page."""
    try: import dashboard as dash   # reads the local files; writes nothing when imported
    except Exception as e:           # a bad data file: the tabs that need it say so, Actions and History still appear
        print(f"tabs: dashboard.py data failed: {type(e).__name__}: {e}", file=sys.stderr); dash = None
    actions = dict(n=F["_nopen"], html=(
        f'{F["qsec"]}<h2>Now and next</h2>'
        f'<div class="legend"><span>Stages:</span>{F["legend"]}<span>Dashed line: part of it is already in build {F["pub"]}.</span></div>'
        '<div class="fbar"><input class="fb" id="af" type="search" placeholder="Filter actions (number, words, who, job name)" aria-label="Filter actions">'
        '<span role="group" aria-label="Quick filters"><button type="button" class="fchip" data-chip="waiting" aria-pressed="false">Waiting on the owner</button> '
        '<button type="button" class="fchip" data-chip="building" aria-pressed="false">Building</button> '
        '<button type="button" class="fchip" data-chip="none" aria-pressed="false">Not scheduled</button>'
        '<button type="button" class="fchip" data-chip="pending" data-m="done" aria-pressed="false" hidden>Verdict pending</button> '
        '<button type="button" class="fchip" data-chip="partly" data-m="done" aria-pressed="false" hidden>Partly delivered</button></span>'
        '<span class="filt" id="filt" aria-live="polite"></span>'
        f'<span class="fmodes" role="group" aria-label="Open or completed actions"><button type="button" class="fmode" data-mode="open" aria-pressed="true">Open {F["_nopen"]}</button>'
        f'<button type="button" class="fmode" data-mode="done" aria-pressed="false">Completed {F["_ncomp"]}</button></span></div>'
        f'<div class="band"><div class="left" aria-label="Actions"><div class="lm" data-mode="open">{F["left"] or empty("No open actions: each open action appears here with its stage and the build it is aimed at.")}</div>'
        f'<div class="lm" data-mode="done" hidden>{F["left_done"] or empty("No completed actions yet: they appear here under the published build that delivered them.")}</div></div><div></div>'
        f'<div class="right" aria-label="Builds"><div class="rm" data-mode="open">{F["right"]}</div><div class="rm" data-mode="done" hidden>{F["right_done"]}</div></div><svg class="links" aria-hidden="true"></svg></div>'))
    history = dict(n=F["_ndone"], html=(
        '<h2>Finished actions, newest build first</h2>'
        '<div class="fbar"><input class="fb" id="hf" type="search" placeholder="Search finished actions (number, words, build, date)" aria-label="Search finished actions">'
        '<span class="filt" id="hres" aria-live="polite"></span></div>'
        f'<div class="scroll"><table id="hist"><tr><th>No</th><th>Asked</th><th>Action</th><th>Status</th></tr>{F["hist"]}</table></div>'
        + ("" if F["hist"] else empty("No finished actions yet: they appear here grouped by the build that delivered them."))
        + f'<p><button id="hall" type="button"></button></p><h2>Answered questions ({F["nqans"]})</h2><div class="scroll hx">{F["qans"]}</div>'
        '<details><summary>Earlier finished items (D rows) and actions dropped by the owner</summary>'
        f'<h4>Finished before the numbered list</h4><div class="scroll hx"><table><tr><th>No</th><th>Asked</th><th>Action</th><th>Done in</th></tr>{F["dtab"]}</table></div>'
        f'<h4>Dropped by the owner</h4><div class="scroll hx"><table><tr><th>No</th><th>Asked</th><th>Action</th><th>Why dropped</th></tr>{F["drop"]}</table></div></details>'))
    T = dict(actions=actions, history=history,
             builds=guard("Builds", lambda: builds_tab(am, dash, D, F)),
             machines=guard("Machines", lambda: machines_tab(am, dash, D)),
             jobs=guard("Jobs", lambda: jobs_tab(am, dash, D, F)),
             health=guard("Health", lambda: health_tab(am, dash, D, F)))
    if "jf" not in T["jobs"]["html"]:   # the job filter script needs its elements even when the tab failed
        T["jobs"]["html"] += '<input id="jf" hidden><span id="jn"></span><button id="jall" hidden></button>'
    tabbar = "".join(f'<button type="button" role="tab" id="t-{k}" data-tab="{k}" aria-controls="tab-{k}" aria-selected="{"true" if k == "actions" else "false"}" tabindex="{0 if k == "actions" else -1}">'
                     f'{lab}<span class="n">{T[k]["n"]}</span></button>' for k, lab in TABS)
    panels = "".join(f'<section role="tabpanel" id="tab-{k}" aria-labelledby="t-{k}"{"" if k == "actions" else " hidden"}>{T[k]["html"]}</section>' for k, _ in TABS)
    nrun = T["jobs"]["n"]
    np_ = T["health"]["n"]; nq = F["nq"]
    probs = f'<a class="pill bad" href="#health">{np_} tracker problem{"" if np_ == 1 else "s"}</a>' if np_ else ""
    qtext = f'{nq} question{"" if nq == 1 else "s"} for you' if nq else "No questions"
    now = am.NOW
    return PAGE.format(project=am.esc(am.C.PROJECT), css=am.CSS + CSS, js=am.JS + JS, build_html=F["build_html"], work_html=F["work_html"], qtext=qtext, qred=" red" if nq else "",
                       probs=probs, nready=len(dash.ready) if dash else "?", gen=f"{now.day} {now:%b %H:%M}", epoch=int(now.timestamp() * 1000),
                       tabbar=tabbar, panels=panels, templates=F["templates"])

def write_redirect(path):
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f: f.write(REDIRECT)
    os.replace(tmp, path)

if __name__ == "__main__":
    am = load_actions_map()
    am.render(am.load_all())
