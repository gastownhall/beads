#!/usr/bin/env python3
"""selfcheck.py: Beads Local checks itself every sync round (every mismatch it looks for was once found by hand).
Each check compares two things that must agree, so a mismatch is caught by the tracker before a person sees it. Writes selfcheck.txt (one finding per line, "OK" when none) and prints only
findings that are NEW since the last round; wait-ended.sh wakes the lead on new findings. Reads local files only.
  loops      exactly one sync loop runs (two racing loops mark live jobs lost and resume them twice)
  jobs       a job marked missing/lost/ended is not still listed as running on its machine
  published  a build named in a register target is not already published (open action, stale target)
  plan       every open action is in build-plan.txt once (a build, the future pool or tooling), and the plan names no
             unknown or finished action; the register target agrees with the plan
  inflight   the plan holds no build at or below the last published one
  questions  every open question in OWNER-QUESTIONS.md is on the page, and the page shows no answered one
  answers    an answer recorded from the page was applied to OWNER-QUESTIONS.md within two rounds
  page       the actions page was redrawn in the last 10 minutes
  replan     a re-plan asked for when a build was published is done within 2 hours"""
import os, re, sys, time, glob, json, subprocess
import stagerule, blconfig as C, landqueue, alerts, foundation, hold_guards, find_work
HERE = C.DATA; HOME = stagerule.HOME
OUT = os.path.join(HERE, "selfcheck.txt"); PREV = os.path.join(HERE, ".selfcheck-prev")
REG = C.REGISTER; QF = os.environ.get("BL_QUESTIONS_FILE") or os.path.join(HOME, "OWNER-QUESTIONS.md")
PAGE = os.environ.get("BL_PAGE") or os.path.join(C.DATA, "actions-map.html"); PLAN = os.environ.get("BL_PLAN") or os.path.join(C.DATA, "build-plan.txt")
TAKE = os.environ.get("BL_PUBLISHED_FILE") or os.path.join(HOME, "TAKEOVER.md"); PUB_RE = os.environ.get("BL_PUBLISHED_RE") or r"PUBLISHED build (\d+)"

def rd(p): return stagerule.read(p)
def age_min(p): return (time.time() - os.path.getmtime(p)) / 60 if os.path.exists(p) else None

def checks():
    f = []
    # loops: count running sync-loop.sh processes (own process table only; nothing is stopped here)
    try:
        ps = subprocess.run(["ps", "-ef"], capture_output=True, timeout=20).stdout.decode("utf-8", errors="replace")   # bytes: a stray character must not empty the table
        rows = [l.split() for l in ps.splitlines() if "sync-loop.sh" in l and "grep" not in l]
        pids = {r[1] for r in rows if len(r) > 2}
        n = len([r for r in rows if len(r) > 2 and r[2] not in pids])   # a loop's own subshells have a loop as parent
        if n > 1: f.append(f"loops: {n} sync loops are running; stop all but the one in sync-loop.pid (by PID)")
        pidf = os.path.join(HERE, "sync-loop.pid")   # the loop writes it in the data folder
        alive = os.path.exists(pidf) and open(pidf).read().strip() in pids
        if n == 0 and not alive and len(ps.splitlines()) > 20: f.append("loops: no sync loop is running: the page, plan and job states are not updating")
    except Exception as e: f.append(f"loops: could not read the process table ({e.__class__.__name__})")
    # alerts: warn only when unseen alerts in alerts.txt are older than 30 minutes (the sync loop writes alerts.txt)
    cnt, oldest = alerts.oldest_unseen_age_min(HERE)
    if cnt and oldest is not None and oldest > 30:
        f.append(f"alerts: {cnt} unseen alert(s) in alerts.txt, oldest is {int(oldest)} min old (run wait-ended.sh)")
    # jobs: a job that is not running per jobs.tsv but still listed live in running.tsv; ended recent jobs missing collected/; stale brief paths
    live = {l.split(",")[2] for l in rd(os.path.join(HERE, "running.tsv")).splitlines()[1:] if l.count(",") >= 2}
    col = {os.path.basename(d) for d in glob.glob(os.path.join(HERE, "collected", "*")) if os.path.isdir(d)}
    cut7 = time.strftime("%Y-%m-%d", time.localtime(time.time() - 7 * 86400))
    last = {}; uncol = []; moved_briefs = 0
    for l in rd(os.path.join(HERE, "jobs.tsv")).splitlines():
        c = l.split("\t")
        if len(c) < 8: continue
        last[c[3]] = (c[2].strip(), c[7].strip())
        if c[0][:10] >= cut7 and c[7].strip() == "ended":
            if c[3] not in col and f"{c[2].strip()}-{c[3]}" not in col and c[1].strip() != "this-pc":
                uncol.append(c[3])
            bp = c[6].strip()
            bp_norm = re.sub(r"^/([a-zA-Z])/", lambda m: m.group(1).upper() + ":/", bp) if os.name == "nt" else bp
            if bp_norm and not os.path.isfile(bp_norm) and stagerule.resolve_brief_path(bp):
                moved_briefs += 1
    for j, (k, st) in last.items():
        if st in ("missing", "lost", "ended", "failed", "FAILED-TO-START") or st.startswith("stopped"):
            if j in live or f"{k}-{j}" in live: f.append(f"jobs: {j} is '{st}' in jobs.tsv but its machine still lists it as running")
    if uncol:
        f.append(f"collect: {len(uncol)} ended job(s) from the last 7 days have no collected/ folder ({', '.join(uncol[:6])}{'...' if len(uncol) > 6 else ''})")
    if moved_briefs:
        f.append(f"briefs: {moved_briefs} jobs.tsv row(s) still point to an un-moved job-queue/ brief path")
    # start refusals (e.g. missing base branch): show on Health tab until the job starts
    refused = {}
    for l in rd(os.path.join(HERE, "start-refusals.tsv")).splitlines():
        c = l.split("\t")
        if len(c) >= 4 and c[0][:10] >= cut7:
            refused[c[1].strip()] = c[3].strip()
    for j, reason in refused.items():
        if j in last and last[j][1] != "FAILED-TO-START": continue
        f.append(f"start: {j}: {reason}")
    # orphan finished branches: ended job with a branch/commit not in either land-queue file and not in the published line
    for o in landqueue.orphan_branches(data_dir=HERE):
        f.append(f"orphan: finished branch not queued: {o['job']} ({o['branch']}@{o['sha']})")
    # published / register behind evidence / plan / inflight
    pubs_map = stagerule.published_builds(rd(TAKE), pattern=PUB_RE)
    P = max(pubs_map) if pubs_map else 0
    _, actions, *_ = stagerule.parse_register()
    land_done = stagerule.parse_land(os.path.join(C.OUT, "land-queue-done.txt"))
    land_q = stagerule.parse_land(os.path.join(C.OUT, "land-queue.txt"))
    for aid, reason in stagerule.register_behind_evidence(actions, land_done, pubs_map, land_queue=land_q):
        f.append(f"register: {aid}: {reason}")
    openacts = {a["id"]: a for a in actions if not stagerule.finished(a["status"])}
    known = {a["id"] for a in actions}
    target = {}
    for l in rd(REG).split("\n"):
        c = l.split("|")
        if len(c) >= 8 and re.fullmatch(r"A\d+", c[1].strip()): target[c[1].strip()] = c[6].strip()
    for aid, t in target.items():
        m = re.fullmatch(r"build (\d+)(?: \(plan\))?", t)
        if aid in openacts and m and int(m.group(1)) <= P:
            f.append(f"published: {aid} is open but its target build {m.group(1)} is already published")
    seen = {}
    for l in rd(PLAN).split("\n"):
        if l.startswith("#") or "|" not in l: continue
        k, _, acts = [x.strip() for x in l.split("|", 2)]
        for x in acts.split():
            seen.setdefault(x, []).append(k)
        if k.startswith("build ") and int(k.split()[1]) <= P:
            f.append(f"inflight: the plan still holds {k}, which is published (roll-plan.py should have moved it)")
    for x, ks in seen.items():
        if len(ks) > 1: f.append(f"plan: {x} is planned twice ({', '.join(ks)})")
        if x not in known: f.append(f"plan: {x} is in the plan but not in the register")
        elif x not in openacts and ks[0] != "tooling": f.append(f"plan: {x} is finished but still in the plan ({ks[0]})")
        elif ks[0].startswith("build ") and target.get(x, "") != ks[0] + " (plan)" and x in openacts:
            f.append(f"plan: {x} is in {ks[0]} but its register target says '{target.get(x, '')}'")
    for aid, a in openacts.items():
        st = a["status"].lower()
        if aid not in seen and not st.startswith(("standing", "in force")):
            f.append(f"plan: open action {aid} is in no build, not in the future pool and not in tooling")
    # build-label: issue's build-* label in snapshot/issues.json must agree with build-plan.txt
    snap_issues_path = os.path.join(HERE, "snapshot", "issues.json")
    if os.path.isfile(snap_issues_path):
        try:
            own = stagerule.own_issues(json.load(open(snap_issues_path, encoding="utf-8")))
            for aid in sorted(openacts, key=stagerule.anum):
                ks = seen.get(aid)
                want = stagerule.planned_build_label(ks[0]) if ks else ""
                iss = own.get(aid) if want else None
                if not iss: continue
                have = [l for l in (iss.get("labels") or []) if l.startswith("build-")]
                if have != [want]:
                    f.append(f"build-label: {aid} ({iss['id']}) has {', '.join(have) or 'none'} but plan says {want}")
        except Exception:
            pass
    # questions vs page
    qtext = rd(QF); page = rd(PAGE)
    qopen = set(re.findall(r"^## (Q\d+)\n(?:- [^\n]*\n)*?- status: open", qtext, re.M))
    qpage = set(re.findall(r'class="qcard"[^>]*data-q="(Q\d+)"', page)) or None
    ncards = page.count('class="qcard"')
    if qpage is not None:
        for q in sorted(qopen - qpage): f.append(f"questions: {q} is open but not on the page")
        for q in sorted(qpage - qopen): f.append(f"questions: {q} is on the page but no longer open")
    elif ncards != len(qopen):
        f.append(f"questions: {len(qopen)} open in OWNER-QUESTIONS.md but {ncards} on the page")
    # answers recorded but not applied (answers-new.txt lines: time, Q, ...)
    for l in rd(os.path.join(HERE, "answers-new.txt")).splitlines():
        c = l.split("\t")
        if len(c) >= 2 and re.fullmatch(r"Q\d+", c[1]) and re.search(rf"^## {c[1]}\n(?:- [^\n]*\n)*?- status: open", qtext, re.M):
            try:
                t = time.mktime(time.strptime(c[0], "%Y-%m-%d %H:%M"))
                if time.time() - t > 7 * 60: f.append(f"answers: {c[1]} was answered at {c[0]} but it is still open")
            except ValueError: pass
    # rules checked by code, not memory: no feature job runs while a foundation is open; no two live jobs change the same file
    Q = os.environ.get("BL_QUEUE", os.path.join(HERE, "job-queue")); live = set()
    try: live = {l.split("	")[3] for l in open(os.path.join(HERE, "jobs.tsv"), encoding="utf-8", errors="replace") if l.rstrip().endswith(("running", "started"))}
    except OSError: pass
    try:
        fo = foundation.open_foundations(actions=actions)
        if fo:
            for g in glob.glob(os.path.join(Q, "started", "*.md")):
                h = open(g, encoding="utf-8", errors="replace").readline(); n = re.search(r"name=(\S+)", h)
                if not n or n.group(1) not in live: continue
                if "layer=foundation" in h or "layer=tooling" in h or "layer=check" in h: continue
                t = re.search(r"touches=(\S+)", h)
                hit = foundation.clash(t.group(1) if t else "", fo, Q)
                if hit:
                    f.append(f"gate: feature job {n.group(1)} is running while overlapping foundation work is open ({hit})")
    except Exception: pass
    livek = set()
    try:
        livek = {f"{c[2]}-{c[3]}" for c in (l.split("\t") for l in open(os.path.join(HERE, "jobs.tsv"), encoding="utf-8", errors="replace"))
                 if len(c) > 7 and c[7].strip() in ("running", "started") and not landqueue.is_check_job(c[3].strip(), c[6].strip())}
    except OSError: pass
    try:
        seen = {}
        for l in open(os.path.join(Q, ".livefiles"), encoding="utf-8", errors="replace"):
            n, _, fl = l.strip().partition(" ")
            if fl and n in livek and not fl.startswith("node_modules"): seen.setdefault(fl, set()).add(n)
        for fl, ns in sorted(seen.items()):
            if len(ns) > 1: f.append(f"overlap: {fl} is changed by running jobs {' and '.join(sorted(ns))}")
    except OSError: pass
    # held lines with no fix job (queued or running) and no proof running for >= BL_HELD_STALE_MIN (30) min
    _held_check(f, Q)
    # open register actions with no queued brief, no running job and no active land-queue line
    unclaimed = find_work.find_unclaimed(data_dir=HERE, out_dir=C.OUT, qdir=Q, actions=actions)
    uf = find_work.format_unclaimed_finding(unclaimed)
    if uf:
        f.append(uf)
    a = age_min(PAGE)
    if a is None or a > 10: f.append(f"page: the actions page was last drawn {'never' if a is None else str(int(a)) + ' min ago'}")
    a = age_min(os.path.join(HERE, ".replan-due"))
    if a is not None and a > 120: f.append(f"replan: a re-plan has been due for {int(a)} min ({rd(os.path.join(HERE, '.replan-due')).strip()})")
    return f


def _parse_line_age_min(line, fallback_path):
    """Minutes since the newest timestamp on a land-queue line, falling back to file mtime."""
    now = time.time()
    year = time.localtime(now).tm_year
    stamps = []
    for m in re.finditer(r"\b(\d{4}-\d{2}-\d{2}\s+\d{2}:\d{2})\b", line):
        try: stamps.append(time.mktime(time.strptime(m.group(1), "%Y-%m-%d %H:%M")))
        except ValueError: pass
    for m in re.finditer(r"\b(\d{1,2}\s+[A-Z][a-z]{2}\s+\d{2}:\d{2})\b", line):
        try:
            t = time.mktime(time.strptime(f"{year} {m.group(1)}", "%Y %d %b %H:%M"))
            if t > now + 86400:
                t = time.mktime(time.strptime(f"{year - 1} {m.group(1)}", "%Y %d %b %H:%M"))
            stamps.append(t)
        except ValueError: pass
    if stamps:
        return max(0.0, (now - max(stamps)) / 60.0)
    a = age_min(fallback_path)
    return a if a is not None else 0.0


def _held_check(f, qdir):
    landq = os.environ.get("BL_LANDQ") or os.path.join(C.OUT, "land-queue.txt")
    raw = rd(landq)
    if not raw: return
    stale_min = float(os.environ.get("BL_HELD_STALE_MIN", "30"))
    # Queued non-check briefs
    queued = []
    for p in glob.glob(os.path.join(qdir, "*.md")):
        if not os.path.isfile(p): continue
        txt = rd(p); first = (txt.splitlines() or [""])[0]
        if "layer=check" in first: continue
        m_act = re.search(r"action=(\S+)", first)
        acts = set(re.split(r"[/,]", m_act.group(1))) if m_act else set()
        m_base = re.search(r"base=(\S+)", first)
        queued.append((acts, m_base.group(1) if m_base else "", txt))
    # Running non-check jobs
    run_acts, run_branches = set(), set()
    for l in rd(os.path.join(HERE, "jobs.tsv")).splitlines():
        c = l.split("\t")
        if len(c) < 8 or c[7].strip() not in ("started", "running"): continue
        # a review or test run on the branch counts as attended too (its findings become a fix job by themselves)
        for a in re.split(r"[/,]", c[4].strip()):
            if a: run_acts.add(a)
        if c[5].strip(): run_branches.add(c[5].strip())
    # Running proof (proof-retry.state or cut.lock)
    pstate = hold_guards.active_proof_state(HERE, C.OUT) or {}
    clk = hold_guards.cut_lock_info(C.OUT) or {}
    proof_branches = {x for x in (pstate.get("branch"), clk.get("branch")) if x}
    proof_acts = {x for x in (pstate.get("action"),) if x}
    lines = [l.strip() for l in hold_guards.train_section_lines(raw)]
    live = [x for x in lines if x and not x.startswith("#") and "# KEPT" not in x]
    # a proof started by hand (out/gate-<branch>-*.log written in the last 45 min) is a proof running
    import time as _t
    hand = {os.path.basename(g)[5:] for g in glob.glob(os.path.join(C.OUT, "gate-*.log")) if _t.time() - os.path.getmtime(g) < 45 * 60}
    for i, s in enumerate(lines):
        if not s or s.startswith("#") or "# KEPT" in s or not s.startswith("HOLD "): continue
        act = hold_guards.line_action(s)
        br, _ = stagerule.branch_sha(s)
        # a newer line for the same action on another branch (its fix landed) supersedes this one
        if act and any(hold_guards.line_action(x) == act and stagerule.branch_sha(x)[0] not in (br, None) for x in lines[i + 1:] if x in live):
            f.append(f"superseded: {act}: {br} has a newer line for the same action; retire it (# KEPT)"); continue
        # an explicit wait on another open action is a plan, not neglect
        if re.search(r"\b(?:waits? (?:for|on)|after|touches) A\d+", s): continue
        if br and any(h.startswith(br.split("/")[-1]) for h in hand): continue
        if (act and act in run_acts) or (br and br in run_branches): continue
        if (act and act in proof_acts) or (br and br in proof_branches): continue
        if any((act and act in qa) or (br and (qb == br or br in qt)) for qa, qb, qt in queued): continue
        age = _parse_line_age_min(s, landq)
        if age >= stale_min:
            label = act or br or "held"
            f.append(f"held: {label}: held branch {br or '?'} has no fix job and no proof running ({int(age)} min)")

def main():
    f = checks()
    with open(OUT, "w", encoding="utf-8") as h: h.write(time.strftime("%Y-%m-%d %H:%M") + "\n" + ("\n".join(f) if f else "OK") + "\n")
    prev = set(rd(PREV).splitlines()); new = [x for x in f if x not in prev]
    with open(PREV, "w", encoding="utf-8") as h: h.write("\n".join(f))
    for x in new: print("selfcheck NEW:", x)
    if not f: print("selfcheck: OK")
    return 0

if __name__ == "__main__":
    sys.exit(main())
