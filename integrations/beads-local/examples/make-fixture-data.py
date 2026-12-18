#!/usr/bin/env python
"""make-fixture-data.py DATA_DIR OUT_DIR: writes made-up flow data for the sample project, dated relative to now, so
the page generators have something to show without a tracker, a sync loop or any other machine:
  DATA_DIR: usage.csv (24 h, three machines), running.tsv, jobs.tsv, seen.tsv, snapshot/issues.json + ready.json, sync-loop.log
  OUT_DIR:  build-runs/<n>/*.rc for three finished build cuts (file times set to match)
Everything here is invented. Nothing is read from any tracker or machine."""
import io, json, math, os, sys
from datetime import datetime, timedelta

data, out = sys.argv[1], sys.argv[2]
os.makedirs(os.path.join(data, "snapshot"), exist_ok=True)
now = datetime.now().replace(second=0, microsecond=0)
def w(path, text):
    with io.open(path, "w", encoding="utf-8", newline="\n") as f: f.write(text)
def stamp(d): return d.strftime("%Y-%m-%d %H:%M")
def iso(d): return (d - (datetime.now() - datetime.utcnow())).strftime("%Y-%m-%dT%H:%M:%SZ")

# usage.csv: one sample every 3 minutes for 24 hours
rows = ["time,machine,cpu_percent,mem_percent,jobs,cores"]
for k in range(480, -1, -1):
    t = now - timedelta(minutes=3 * k); x = k / 480.0
    pc = 22 + 30 * max(0, math.sin(x * 9)) + (35 if 60 < k < 90 else 0)
    p2 = 8 if 200 < k < 330 or k < 20 else 55 + 30 * math.sin(x * 17)
    sv = 70 + 25 * math.sin(x * 23) if k < 300 else 12
    rows.append(f"{stamp(t)},this-pc,{pc:.0f},{48 + 6 * math.sin(x * 5):.0f},3,8")
    rows.append(f"{stamp(t)},pc2,,,,unreachable" if 400 < k < 410 else f"{stamp(t)},pc2,{max(2, p2):.0f},{40 + 10 * math.sin(x * 4):.0f},{0 if 200 < k < 330 else 2},16")
    rows.append(f"{stamp(t)},server,{max(3, min(100, sv)):.0f},{35 + 8 * math.sin(x * 3):.0f},{4 if k < 300 else 0},24")
w(os.path.join(data, "usage.csv"), "\n".join(rows) + "\n")

# running now, and the jobs started through job.sh
w(os.path.join(data, "running.tsv"), "time,machine,job,started,action\n"
  f"{stamp(now)},pc2,jobL7,{stamp(now - timedelta(minutes=95))},A3\n"
  f"{stamp(now)},server,grok-undo,{stamp(now - timedelta(minutes=40))},\n"
  f"{stamp(now)},server,prove:trial-104:medium,{stamp(now - timedelta(minutes=12))},\n")
J = [(now - timedelta(hours=26), "server", "astra", "dark", "A4", "trial-103", "briefs/dark.md", "ended"),
     (now - timedelta(hours=5), "pc2", "pc2", "jobL6", "A11", "C:/work/repo2", "briefs/fast-start.md", "ended"),
     (now - timedelta(minutes=95), "pc2", "pc2", "jobL7", "A3", "C:/work/repo1", "briefs/tags-ui.md", "running"),
     (now - timedelta(minutes=40), "server", "grok", "undo", "A5", "trial-104", "briefs/undo.md", "running")]
w(os.path.join(data, "jobs.tsv"), "".join("\t".join([stamp(j[0])] + list(j[1:])) + "\n" for j in J))
w(os.path.join(data, "job-size.tsv"), "# name\tsize\twhy\n" + "".join("\t".join(r) + "\n" for r in [
    ("jobL7", "M", "tags UI with its filter and tests"), ("undo", "L", "a new history layer across the app"),
    ("jobL6", "S", "one start-up measurement"), ("dark", "M", "one theme with its tests")]))

# seen.tsv: what each machine's own process list showed (usage.sh writes it from seen.ps1 and seen-server.sh)
w(os.path.join(data, "seen.tsv"), "time,machine,what,processes,oldest_min,cores_now\n"
  f"{stamp(now)},this-pc,Claude agent,2,180,0.3\n{stamp(now)},this-pc,tests,4,1700,0.0\n"
  f"{stamp(now)},pc2,Claude agent,1,95,0.4\n{stamp(now)},pc2,tests,6,20,3.1\n"
  f"{stamp(now)},server,Grok agent,1,40,0.2\n{stamp(now)},server,proof runner,1,12,9.5\n{stamp(now)},server,test processes,12,11,8.7\n")

# the tracker snapshot the sync writes
def issue(n, title, status, assignee="", hours=30, comments=(), by="lead", labels=None):
    t = now - timedelta(hours=hours)
    return dict(id=f"smp-{n:03x}", title=title, status=status, assignee=assignee, labels=labels or [title.split(":")[0]],
                created_at=iso(t - timedelta(days=2)), updated_at=iso(t), created_by=by, description=title,
                comment_count=len(comments), comments=[dict(author=a, text=x, created_at=iso(now - timedelta(minutes=m))) for a, x, m in comments])
I = [issue(1, "A1: Search box that finds notes by any word", "closed", hours=90),
     issue(2, "A2: Export a note to PDF", "closed", hours=50),
     issue(3, "A3: Tags on notes, with a filter in the list", "in_progress", "jobL7", 1, [("jobL7", "branch job/tags-ui commit 5e0c1aa: filter row added", 35)]),
     issue(4, "A4: Dark theme", "in_progress", "astra-dark", 20, [("astra-dark", "branch job/astra-dark sha 7be21f0; proof green", 1200)]),
     issue(5, "A5: Undo for a deleted note", "in_progress", "grok-undo", 0.5),
     issue(6, "A6: Import notes from plain text files", "open", labels=["A6", "size-S"]),
     issue(7, "A7: A page that lists the keyboard shortcuts", "open"),
     issue(8, "A8: Choose the default font", "blocked", labels=["A8", "waiting-owner"]),
     issue(9, "A9: Sync notes between two PCs", "open", labels=["A9", "size-L"]),
     issue(10, "A10: Keep 15% of the PC free while builds run", "open"),
     issue(11, "A11: The app starts in under 2 seconds", "open", labels=["A11", "worked-on"]),
     issue(12, "A12: Print a note", "open"),
     issue(13, "List flickers when a tag is removed", "open", by="jobL7", labels=["from-pc2"], hours=2)]

# the stage updater (scripts/stage.py) as one sync round would have run it: the same rule, applied to the made-up
# issues, so the snapshot carries one stage-* label per open action, its status and assignee, and a note per change.
# Needs the BL_* settings of render-fixture.sh (the register, land queue and the jobs written above).
sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "scripts"))
import stagerule as R
_, acts, _, _, _ = R.parse_register()
changes = R.plan(acts, I, R.parse_jobs(data), R.parse_land(os.path.join(out, "land-queue.txt")), R.parse_schedule(), R.utcnow())
byid = {i["id"]: i for i in I}
for c in changes:
    i = byid[c["id"]]
    i["labels"] = [l for l in i["labels"] if l not in c["old"]] + ([c["label"]] if c["label"] not in i["labels"] else [])
    if c["status"]: i["status"] = c["status"]
    if c["assignee"] is not None: i["assignee"] = c["assignee"]
    if c["comment"]:
        i["comments"].append(dict(author="tracker-stage", text=c["comment"], created_at=iso(now - timedelta(minutes=6))))
        i["comment_count"] = len(i["comments"])
assert not R.plan(acts, I, R.parse_jobs(data), R.parse_land(os.path.join(out, "land-queue.txt")), R.parse_schedule(), R.utcnow()), "fixture stages not settled"
# the latest round (the log below: the first round wrote the changes, the later ones found nothing to change)
w(os.path.join(data, "stage-last.json"), json.dumps(dict(changes=0, waiting=0, failed=0, calls=0, seconds=1.9, kinds={},
                                                         at=now.strftime("%Y-%m-%d %H:%M:%S"))))
w(os.path.join(data, "snapshot", "issues.json"), json.dumps(I, indent=1))
w(os.path.join(data, "snapshot", "ready.json"), json.dumps([i for i in I if i["status"] == "open" and i["title"][:3] in ("A6:", "A7:", "A12")], indent=1))

# the loop's log: three rounds
L = []
for back, extra in ((6, ["COLLECTED jobL6 (exit 0 " + (now - timedelta(minutes=7)).strftime("%Y-%m-%dT%H:%M:%S") + "): pc2/job/fast-start@2d90a1c (pushed) | RESULT: done. Branch job/fast-start. | files in collected/jobL6"]),
                    (3, ["pc2/2026-sample-1.json OK by jobL7: comments add smp-003 branch job/tags-ui commit 5e0c1aa: filter row added"]),
                    (0, [])):
    L.append((now - timedelta(minutes=back)).strftime("== %H:%M:%S"))
    L.append("tracker link settle: 3 live job(s); 0 issue(s) back to open (own issues of open actions: stage.py)")
    n = len(changes) if back == 6 else 0
    L.append(f"tracker link stage: {n} issue(s) differ; {n} written in {n} call(s), 0 waiting, 0 failed, {round(2.8 * n, 1)} s")
    L += extra
    L.append(f"tracker link pc2+server: {len(extra)} request(s), {sum(' OK ' in e for e in extra)} applied, 0 waiting; snapshot {len(I)} issues, 3 ready")
    L.append("dashboard written; 3 running")
w(os.path.join(data, "sync-loop.log"), "\n".join(L) + "\n")
w(os.path.join(data, "sync-loop.pid"), "0\n")
for m in ("pc2", "server"): w(os.path.join(data, ".names-" + m), "")

# three finished build cuts: step files whose times are the step ends
STEPS = [("a_affected", 240), ("b_build", 600), ("c_medium", 1020), ("d_checks", 900), ("e_print", 180), ("f_timing", 300)]
for n, end in ((101, now - timedelta(days=6, hours=2)), (102, now - timedelta(days=4, hours=1)), (103, now - timedelta(days=2, hours=3))):
    d = os.path.join(out, "build-runs", str(n)); os.makedirs(d, exist_ok=True)
    t = end - timedelta(seconds=sum(s for _, s in STEPS))
    for k, secs in STEPS:
        t += timedelta(seconds=secs); p = os.path.join(d, k + ".rc"); w(p, f"{k} rc=0 {secs}s\n"); os.utime(p, (t.timestamp(), t.timestamp()))
print("fixture data written to", data, "and", os.path.join(out, "build-runs"))
