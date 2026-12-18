#!/usr/bin/env python3
"""foundation.py: mark actions as foundation in the tracker database (owner 9 Dec: "mark a job in beads local as foundation and
any new job should look at foundation first"). The label `foundation` on the action's own issue is the truth; autostart.sh starts
foundation briefs first and holds feature briefs while any overlapping foundation action is open; selfcheck.py calls the same
clash() rule so both agree.
Usage:
  python foundation.py add A<n>...  |  remove A<n>...  |  list  |  open
  python foundation.py clash <touches> [open_foundations] [queue_dir]"""
import glob, json, os, re, sys
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import stagerule, blconfig as C
from size import bd

def issues():
    return stagerule.own_issues(json.loads(stagerule.read(os.path.join(C.DATA, "snapshot", "issues.json")) or "[]"))

def all_foundations(own=None):
    own = issues() if own is None else own
    return sorted((a for a, i in own.items() if "foundation" in (i.get("labels") or [])), key=stagerule.anum)

def open_foundations(own=None, actions=None):
    if actions is None:
        _, actions, *_ = stagerule.parse_register()
    st = {x["id"]: x["status"] for x in actions}
    return [a for a in all_foundations(own) if not stagerule.finished(st.get(a, ""))]

def scan_foundation_briefs(queue_dir, open_f):
    """Pre-scan queued and started foundation briefs once per round -> [(first_action, [touch, ...]), ...]."""
    openf = set(open_f.split()) if isinstance(open_f, str) else set(open_f or ())
    if not openf: return []
    qdir = queue_dir or os.environ.get("BL_QUEUE") or os.path.join(C.DATA, "job-queue")
    out = []
    for f in glob.glob(os.path.join(qdir, "*.md")) + glob.glob(os.path.join(qdir, "started", "*.md")):
        h = stagerule.read(f).splitlines()
        h = h[0] if h else ""
        if "layer=foundation" not in h: continue
        a = re.search(r"action=(\S+)", h); t = re.search(r"touches=(\S+)", h)
        if not a: continue
        matched = sorted(stagerule.action_ids(a.group(1)) & openf, key=stagerule.anum)
        if not matched: continue
        ts = [x.strip().rstrip("/") for x in (t.group(1) if t else "unknown").split(",") if x.strip()]
        if any(x.startswith("unknown") for x in ts): continue   # an undeclared foundation cannot be checked; it does not block everything
        out.append((matched[0], ts))
    return out

def clash(touches, open_f=None, queue_dir=None, foundation_briefs=None):
    """Return a non-empty clash reason when a feature brief's touches= meet any open foundation brief's touches=, else ''."""
    openf = set(open_f.split()) if isinstance(open_f, str) else set(open_f if open_f is not None else open_foundations())
    if not openf: return ""
    want = [x.strip().rstrip("/") for x in (touches or "").split(",") if x.strip()]
    if not want or any(w.startswith("unknown") for w in want): return "no touches= on the feature"
    fbriefs = foundation_briefs if foundation_briefs is not None else scan_foundation_briefs(queue_dir, openf)
    hits = []
    for aid, ts in fbriefs:
        for w in want:
            for x in ts:
                if w == x or w.startswith(x + "/") or x.startswith(w + "/"):
                    hits.append(aid + ":" + x)
    return " ".join(sorted(set(hits))[:4])

def main():
    if len(sys.argv) < 2: sys.exit(__doc__)
    cmd, ids = sys.argv[1], sys.argv[2:]
    if cmd == "clash":
        touches = ids[0] if len(ids) > 0 else ""
        open_f = ids[1] if len(ids) > 1 else None
        qdir = ids[2] if len(ids) > 2 else None
        hit = clash(touches, open_f, qdir)
        if hit: print(hit)
        return
    own = issues()
    if cmd in ("add", "remove"):
        for a in ids:
            i = own.get(a)
            if not i: print(f"foundation: {a} has no issue in the tracker snapshot"); continue
            bd("update", i["id"], "--add-label" if cmd == "add" else "--remove-label", "foundation")
            if cmd == "add": bd("comments", "add", i["id"], "marked foundation: other work waits until it is finished")
            print(f"foundation: {a} ({i['id']}) {'marked' if cmd == 'add' else 'unmarked'}")
    elif cmd == "list":
        print(" ".join(all_foundations(own)))
    elif cmd == "open":
        print(" ".join(open_foundations(own)))
    else: sys.exit(__doc__)

if __name__ == "__main__":
    main()
