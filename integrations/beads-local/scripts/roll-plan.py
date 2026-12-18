#!/usr/bin/env python3
"""roll-plan.py: keep build-plan.txt five builds ahead of the last published build, and the register's target column in
step with it (a rolling five-build plan: whenever a planned build is published, a new fifth build is created from the
future pool, and the lead is asked to re-organise and re-prioritise the five).
Run by sync-loop.sh every round. Pure local files; quiet unless something changed.
  1. N = the highest published build in $BL_PUBLISHED_FILE (pattern $BL_PUBLISHED_RE), or the one build after it already
     being cut (a folder <n> in $BL_CUTS_DIR).
  2. a planned build <= N is complete: its unfinished actions go to the front of the next planned build.
  3. finished actions (register status Done or Dropped) leave the plan.
  4. builds N+1..N+5 must exist; each missing one is created and takes the first ROLL_TAKE actions of the future pool.
  5. each planned action's register target becomes "build B (plan)"; future-pool actions get "future (plan)".
     Tooling rows and actions not in the plan are left alone."""
import subprocess, os, re, sys
import stagerule, blconfig as C
HERE = C.DATA; HOME = stagerule.HOME
PLAN = os.environ.get("BL_PLAN") or os.path.join(C.DATA, "build-plan.txt"); REG = C.REGISTER
TAKE = os.environ.get("BL_PUBLISHED_FILE") or os.path.join(HOME, "TAKEOVER.md")   # the file that records published builds
PUB_RE = os.environ.get("BL_PUBLISHED_RE") or r"PUBLISHED build (\d+)"
CUTS = os.environ.get("BL_CUTS_DIR") or os.path.join(C.OUT, "build-runs")              # a folder <n> per build already being cut
AHEAD = 5; ROLL_TAKE = int(os.environ.get("ROLL_TAKE", "8")); CAP = int(os.environ.get("ROLL_CAP", "12"))   # a build of 78 actions is unreadable

def write(path, text, crlf):
    tmp = path + ".roll.tmp"
    with open(tmp, "w", encoding="utf-8", newline="") as f: f.write(text.replace("\n", "\r\n") if crlf else text)
    os.replace(tmp, path)

def main():
    pubs = [int(x) for x in re.findall(PUB_RE, stagerule.read(TAKE))]
    if not pubs: print("roll-plan: no published build found in " + TAKE + ""); return
    N = max(pubs)
    # a build already being cut or cut (out/build-runs/<n>) is taken: the five planned builds come after it
    cut = [int(d) for d in os.listdir(CUTS) if d.isdigit()] if os.path.isdir(CUTS) else []
    flight = N + 1 if (N + 1) in cut else None   # the build right after the last published may be being cut: NOT published
    raw = stagerule.read(PLAN); head = [l for l in raw.split("\n") if l.startswith("#")]
    builds, future, tooling, notes = {}, [], [], {}
    for l in raw.split("\n"):
        if l.startswith("#") or "|" not in l: continue
        k, theme, acts = [x.strip() for x in l.split("|", 2)]; acts = acts.split()
        if k.startswith("build "): b = int(k.split()[1]); builds[b] = acts; notes[b] = theme
        elif k == "future": future = acts; notes["future"] = theme
        elif k == "tooling": tooling = acts; notes["tooling"] = theme
    _, actions, *_ = stagerule.parse_register()
    status = {a["id"]: a["status"] for a in actions}
    done = lambda x: stagerule.finished(status.get(x, ""))
    log = []
    for b in sorted(builds):                                   # 2. complete builds hand their rest forward
        if b <= N:
            rest = [x for x in builds.pop(b) if not done(x)]; notes.pop(b, None)
            nxt = min([c for c in builds if c > N], default=N + 1)
            builds.setdefault(nxt, []); notes.setdefault(nxt, "carried forward")
            builds[nxt] = rest + [x for x in builds[nxt] if x not in rest]
            if rest: log.append(f"build {b} published: {len(rest)} unfinished action(s) moved to build {nxt}")
    for b in builds:                                           # 3. finished actions leave
        gone = [x for x in builds[b] if done(x)]
        if gone: builds[b] = [x for x in builds[b] if not done(x)]; log.append(f"build {b}: {' '.join(gone)} finished, left the plan")
    future = [x for x in future if not done(x)]
    try: FOUND = set(subprocess.run([sys.executable, os.path.join(os.path.dirname(os.path.abspath(__file__)), "foundation.py"), "open"], capture_output=True, text=True, timeout=120).stdout.split())
    except Exception: FOUND = set()
    over = []                                                  # 3b. no build holds more than CAP: the rest flows to the next build, then the pool
    for b in sorted(builds):
        if b <= N: continue
        builds[b] = over + builds[b]; over = []
        builds[b] = [x for x in builds[b] if x in FOUND] + [x for x in builds[b] if x not in FOUND]   # foundations first (owner 7 Dec, A156): the cap moves features on, not foundations
        if len(builds[b]) > CAP: over = builds[b][CAP:]; builds[b] = builds[b][:CAP]; log.append(f"build {b}: {len(over)} action(s) over {CAP} moved on")
    future = over + [x for x in future if x not in over]
    last = (flight if flight and flight not in builds else N) + AHEAD   # an unplanned build being cut does not use a plan slot
    for b in range(N + 1, last + 1):                           # 4. five builds ahead
        if b not in builds and b != flight:
            builds[b], future = future[:ROLL_TAKE], future[ROLL_TAKE:]; notes[b] = "new build: next actions from the future pool"
            log.append(f"build {b} created with {' '.join(builds[b]) or 'nothing (future pool empty)'}")
    for b in [c for c in builds if c > last]:              # beyond the window: back to the front of the pool
        future = builds.pop(b) + future; notes.pop(b, None)
    body = [f"build {b} | {notes.get(b, '')} | {' '.join(builds[b])}" for b in sorted(builds)]
    body += [f"future | {notes.get('future', 'in priority order')} | {' '.join(future)}",
             f"tooling | {notes.get('tooling', 'standing rules and tracker work (no build)')} | {' '.join(tooling)}"]
    new = "\n".join(head + body) + "\n"
    if new != raw: write(PLAN, new, False)
    target = {x: f"build {b} (plan)" for b in builds for x in builds[b]}   # 5. register target column
    target.update({x: "future (plan)" for x in future})
    with open(REG, "rb") as f: rb = f.read()
    crlf = b"\r\n" in rb; text = stagerule.read(REG); out = []; changed = 0
    for line in text.split("\n"):
        c = line.split("|")
        if len(c) >= 8 and c[1].strip() in target and c[6].strip() != target[c[1].strip()] and not done(c[1].strip()):
            val = stagerule.check_register_cell(target[c[1].strip()], c[1].strip() + " target")
            c[6] = " " + val + " "; line = "|".join(c); changed += 1
        out.append(line)
    if changed: write(REG, "\n".join(out), crlf); log.append(f"register: {changed} target(s) set from the plan")
    if any("published" in m for m in log):   # when a build finishes, the lead re-organises and re-prioritises the next five
        with open(os.path.join(HERE, ".replan-due"), "w", encoding="utf-8") as f: f.write(f"build {N} published: re-plan builds {N+1}-{N+AHEAD}" + chr(10))
    for m in log: print("roll-plan:", m)

if __name__ == "__main__":
    sys.exit(main())
