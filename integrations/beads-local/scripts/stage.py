#!/usr/bin/env python
"""stage.py [--dry-run] [--in-sync] [--cap N] [--issues FILE]: writes every open action's stage into the tracker (the
tracker holds each action's live stage, updated automatically; the status page only reflects it). The rule is stagerule.py.
Run by sync.sh every round right after settle.py; apply.py then writes the snapshot the page reads.
Writes only what changed: one `update` per issue (status in_progress<->open, assignee, one stage-* label in, the old out),
one comment per real transition. Issues first labelled asked/designed with nothing else changing go in one batched
update per label. Closes an issue only when the register calls its action Done or dropped; never touches priority or title, never touches issues without an action number.
Cap: BL_STAGE_CAP tracker calls (default 40) and BL_STAGE_SECS seconds (default 120) per round; the rest waits for the
next round. Writes nothing when running.tsv is older than 15 min (cannot tell what is live).
State for the Health tab: stage-last.json in BL_DATA (not written by a dry run).
--issues FILE: read the issue list from a saved file (for example snapshot/issues.json) instead of the tracker; with
--dry-run this needs no tracker at all."""
import io, os, sys, json, time, subprocess, datetime
from collections import Counter
here = os.path.dirname(os.path.abspath(__file__)); sys.path.insert(0, here)
import stagerule as R
import blconfig as C
dry = "--dry-run" in sys.argv or "--dry" in sys.argv
CAP = int(sys.argv[sys.argv.index("--cap") + 1]) if "--cap" in sys.argv else int(os.environ.get("BL_STAGE_CAP") or "40")
SECS = float(os.environ.get("BL_STAGE_SECS") or "120")
TRIAL = os.environ.get("BL_STAGE_TRIAL") == "1"   # a trial against another tracker (BL_TRACKER/BL_BD): own state and lock, no wait on the sync
STATE = os.path.join(C.DATA, "stage-last-trial.json" if TRIAL else "stage-last.json")
sys.stdout.reconfigure(encoding="utf-8", errors="replace")

def bd(*a):
    r = subprocess.run([C.BASH, C.BD, *a], capture_output=True, text=True, encoding="utf-8", env=dict(os.environ, BEADS_ACTOR="tracker-stage"))
    return r.returncode, (r.stdout or r.stderr or "").strip()

def state(**k):
    if dry: return
    k["at"] = datetime.datetime.now().strftime("%Y-%m-%d %H:%M:%S"); k["tracker"] = C.BD
    tmp = STATE + ".tmp"
    with io.open(tmp, "w", encoding="utf-8") as f: json.dump(k, f)
    os.replace(tmp, STATE)

def calls_for(changes):
    """-> list of (bd args, [changes it settles]). Batches pure single-label additions (no status, assignee, comment or removals)."""
    out, batch = [], {}
    for c in changes:
        adds = c.get("add_labels") if "add_labels" in c else ([c["label"]] if c.get("add") else [])
        if c["status"] is None and c["assignee"] is None and c["comment"] is None and not c["old"] and len(adds) == 1:
            batch.setdefault(adds[0], []).append(c); continue
        if c["status"] == "closed":   # close --force handles stale blockers on an action the register already marked Done
            cmds = []
            if c["old"]:
                u = ["update", c["id"]]
                for o in c["old"]: u += ["--remove-label", o]
                cmds.append(u)
            cl = ["close", c["id"], "--force"]
            if c["comment"]: cl += ["--reason", c["comment"]]
            cmds.append(cl)
            out.append((cmds, [c])); continue
        a = ["update", c["id"]]
        if c["status"]: a += ["-s", c["status"]]
        if c["assignee"] is not None: a += ["-a", c["assignee"]]
        for lb in adds: a += ["--add-label", lb]
        for o in c["old"]: a += ["--remove-label", o]
        if c["assignee"] is not None: a += ["--force"]   # an ended job's or another job's claim is replaced on purpose
        out.append(([a] + ([["comments", "add", c["id"], c["comment"]]] if c["comment"] else []), [c]))   # never split by the cap
    for lab, cs in batch.items():
        for k in range(0, len(cs), 50):
            part = cs[k:k + 50]
            out.append(([["update"] + [c["id"] for c in part] + ["--add-label", lab]], part))
    return out

def main():
    t0 = time.time()
    rt = os.path.join(C.DATA, "running.tsv")
    if not os.path.exists(rt) or time.time() - os.path.getmtime(rt) > 900:
        print("stage: the list of running jobs is older than 15 min; nothing written (cannot tell what is live)")
        state(changes=0, waiting=None, failed=0, seconds=round(time.time() - t0, 1), skipped="running.tsv older than 15 min"); return
    if "--issues" in sys.argv:   # a saved list (the snapshot) instead of calling the tracker
        issues = json.load(io.open(sys.argv[sys.argv.index("--issues") + 1], encoding="utf-8"))
    else:
        rc, o = bd("list", "--all", "--json", "--limit", "0")
        if rc != 0 or not o.startswith("["):
            print("stage FAILED: the tracker list could not be read: " + o[:200]); state(changes=0, waiting=None, failed=1, seconds=round(time.time() - t0, 1)); return
        issues = json.loads(o)
    _, actions, _, _, _ = R.parse_register()
    jobs = R.parse_jobs(); land = R.parse_land(os.path.join(C.OUT, "land-queue.txt")); sched = R.parse_schedule(); bplan = R.parse_plan()
    changes = R.plan(actions, issues, jobs, land, sched, R.utcnow(), build_plan=bplan)
    todo = calls_for(changes)
    failed = 0; ncalls = 0; settled = set()
    for unit, cs in todo:
        if ncalls >= CAP or time.time() - t0 > SECS: break
        ok = True
        for args in unit:
            ncalls += 1
            if dry: print("would run: bd " + " ".join(x if " " not in x else repr(x) for x in args)); continue
            rc, o = bd(*args)
            if rc != 0: ok = False; failed += 1; print("stage FAILED: bd " + " ".join(args)[:160] + ": " + o[-200:]); break
        if ok: settled |= {c["id"] for c in cs}
    done = len(settled); waiting = len(changes) - done
    kinds = Counter(c["label"][6:] for c in changes if c["id"] in settled)
    secs = round(time.time() - t0, 1)
    print(f"stage{' (dry)' if dry else ''}: {len(changes)} issue(s) differ; {done} written in {ncalls} call(s) ({', '.join(f'{k} {v}' for k, v in sorted(kinds.items())) or 'none'}), "
          f"{waiting} waiting, {failed} failed, {secs} s")
    state(changes=done, waiting=waiting, failed=failed, calls=ncalls, seconds=secs, kinds=dict(kinds))

if __name__ == "__main__":
    lock = os.path.join(C.DATA, ".stage-trial.lock" if TRIAL else ".stage.lock")
    if os.path.isdir(lock) and time.time() - os.path.getmtime(lock) > 900: os.rmdir(lock); print("stage: removed a lock older than 15 min")
    if dry: main(); sys.exit(0)
    if not TRIAL and "--in-sync" not in sys.argv and os.path.isdir(os.path.join(C.DATA, ".sync.lock")):
        print("stage: a sync round is running; run again after it (or let the round do it)"); sys.exit(0)
    try: os.mkdir(lock)
    except FileExistsError: print("stage: another stage.py is running, skipped"); sys.exit(0)
    try: main()
    finally: os.rmdir(lock)
