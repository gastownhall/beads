#!/usr/bin/env python3
"""deps.py: what each action waits for, kept in the tracker database as `blocks` dependencies (so nobody has to ask).
Usage: python deps.py add A<n> A<m>...   (A<n> waits for each A<m>)
       python deps.py remove A<n> A<m>...
       python deps.py show [A<n>...]       (each action and the open actions it still waits for)
The page shows "Waits for: A<m> ..." on every action (a prerequisite being worked on now blinks), and autostart.sh holds a
brief until every prerequisite of its action is finished."""
import os, sys, json
import stagerule, blconfig as C
from size import bd

def snapshot():
    return json.loads(stagerule.read(os.path.join(C.DATA, "snapshot", "issues.json")))

def waits(issues=None, own=None):
    """{action: [actions it waits for]} from blocks dependencies between the actions' own issues."""
    issues = issues if issues is not None else snapshot(); own = own or stagerule.own_issues(issues)
    by_issue = {i["id"]: a for a, i in own.items()}; out = {}
    for a, i in own.items():
        for d in i.get("dependencies") or []:
            if d.get("type", "blocks") == "blocks" and d.get("issue_id") == i["id"] and d.get("depends_on_id") in by_issue:
                out.setdefault(a, []).append(by_issue[d["depends_on_id"]])
    return out

def open_waits(a, w=None, status=None):
    w = w if w is not None else waits()
    if status is None:
        _, actions, *_ = stagerule.parse_register(); status = {x["id"]: x["status"] for x in actions}
    return [b for b in w.get(a, []) if not stagerule.finished(status.get(b, ""))]

def main():
    if len(sys.argv) < 2: sys.exit(__doc__)
    cmd, ids = sys.argv[1], sys.argv[2:]
    own = stagerule.own_issues(snapshot())
    if cmd in ("add", "remove"):
        if len(ids) < 2: sys.exit(__doc__)
        a, pre = ids[0], ids[1:]
        if a not in own: sys.exit(f"deps: {a} has no issue in the tracker snapshot")
        for b in pre:
            if b not in own: print(f"deps: {b} has no issue; skipped"); continue
            bd("dep", "add" if cmd == "add" else "remove", own[a]["id"], own[b]["id"])
            print(f"deps: {a} {'now waits for' if cmd == 'add' else 'no longer waits for'} {b}")
    elif cmd == "show":
        w = waits(); _, actions, *_ = stagerule.parse_register(); st = {x["id"]: x["status"] for x in actions}
        for a in sorted(ids or w, key=lambda x: int(x[1:])):
            print(f"{a}: waits for {' '.join(open_waits(a, w, st)) or 'nothing open'}")
    else: sys.exit(__doc__)

if __name__ == "__main__":
    main()
