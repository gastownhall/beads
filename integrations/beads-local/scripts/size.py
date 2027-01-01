#!/usr/bin/env python3
"""size.py: record a job's planned size in the tracker database (owner 8 Dec: "save it in the planning phase in beads local db").
Usage: python size.py A<n> S|M|L "why"   (S under an hour, M 1-3 hours, L 3 hours or more)
Sets the label size-S/size-M/size-L on the action's own issue (removing any other size label) and adds a comment
"size: <word>, <why>". The page reads the label from the snapshot. job.sh calls this when a job starts."""
import os, sys, json, subprocess
HERE = os.path.dirname(os.path.abspath(__file__)); sys.path.insert(0, HERE)
import blconfig as C, stagerule
BASH = C.BASH
WORD = {"S": "small", "M": "medium", "L": "large"}

def bd(*a):
    r = subprocess.run([BASH, C.BD, *a], capture_output=True, text=True, encoding="utf-8", env=dict(os.environ, BEADS_ACTOR="tracker-size"))
    if r.returncode: sys.exit(f"size: bd {' '.join(a[:2])} failed: {(r.stderr or r.stdout).strip()[:300]}")
    return r.stdout

def main():
    if len(sys.argv) < 3 or sys.argv[2] not in WORD: sys.exit(__doc__)
    aid, sz, why = sys.argv[1], sys.argv[2], " ".join(sys.argv[3:]).strip() or "no reason given"
    issues = json.loads(stagerule.read(os.path.join(C.DATA, "snapshot", "issues.json")))
    own = stagerule.own_issues(issues).get(aid)
    if not own: sys.exit(f"size: {aid} has no issue in the tracker snapshot")
    old = [l for l in (own.get("labels") or []) if l.startswith("size-") and l != f"size-{sz}"]
    a = ["update", own["id"], "--add-label", f"size-{sz}"]
    for o in old: a += ["--remove-label", o]
    bd(*a); bd("comments", "add", own["id"], f"size: {WORD[sz]}, {why}")
    print(f"size: {aid} ({own['id']}) is {WORD[sz]}")

if __name__ == "__main__":
    main()
