#!/usr/bin/env python3
"""stagerule.py: the ONE rule for an action's stage and for "in progress". The tracker holds each action's live stage,
updated automatically by stage.py; the status page only reflects it. Pure: reads local files, never calls the tracker.
Used by stage.py (writes the stage to the tracker), settle.py (reopens stale claims on other issues), pages/actions-map.py
(the register, schedule, land-queue and job parsers live here so the page and the updater read the same facts) and
test_stage.py.

Stage of an open action, highest first (labels in the tracker):
  stage-built      a land-queue line names it (comment lines '#' do not count)
  stage-building   a job is running on it now: a live job whose brief covers it (every action the brief names), or the
                   issue is held by a live job, or held by hand (a session, not a job) and updated in the last GRACE hours
  stage-worked-on  a job that covered it ended and no land-queue line names it
  stage-designed   the register notes or a schedule row's ruling say ruled / design note / spec
  stage-asked      otherwise
Done or dropped in the register = published (5): no label is written.
In progress (status) follows liveness only: in_progress exactly while the action has a holder (holder()), whatever its label.
Settings (blconfig.py): BL_REGISTER, BL_SCHEDULE_FILE, BL_OUT (land-queue.txt), BL_DATA (jobs.tsv, running.tsv),
BL_ACTION_PREFIX, BL_BRANCH_PREFIX, BL_CLAIM_GRACE_H (default 6).
"""
import codecs, os, re, sys
from datetime import datetime, timezone

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import blconfig as C   # settings: config/README.md

HOME, OUT, DATA = C.HOME, C.OUT, C.DATA
P = re.escape(C.PREFIX)                    # the letter(s) before an action number
AK = P + r"\d+"                            # an action key, e.g. A123
BP = re.escape(C.BRANCH_PREFIX)
GRACE_H = float(os.environ.get("BL_CLAIM_GRACE_H") or "6")
CTRL = re.compile(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
LABELS = ["stage-asked", "stage-designed", "stage-building", "stage-worked-on", "stage-built"]
LABEL_STAGE = {"stage-asked": 1, "stage-designed": 2, "stage-building": 3, "stage-worked-on": 3, "stage-built": 4}

def _cp1252(err):  # a hand-kept register is mostly UTF-8 with a stray Windows-1252 byte or two
    bad = err.object[err.start:err.end]
    return (bad.decode("cp1252", errors="replace"), err.end)
codecs.register_error("cp1252fallback", _cp1252)

def read(path):
    try:
        with open(path, "rb") as f: return f.read().decode("utf-8", errors="cp1252fallback").replace("\r\n", "\n")
    except OSError: return ""
def clean(s): return " ".join(CTRL.sub(" ", s).split())
def cut(s, n):
    s = " ".join(str(s).split())
    if len(s) <= n: return s
    c = s[:n].rsplit(" ", 1)[0].rstrip(",;:.(-")
    return (c or s[:n]) + "..."
def anum(aid):
    """Sort key of an action key: 'A12' -> 12."""
    m = re.search(r"\d+", aid or ""); return int(m[0]) if m else 0
def action_ids(text):
    """All action keys (e.g. 'A62/A3/A121') in a jobs.tsv action column or brief header."""
    return set(re.findall(r"(?<![A-Za-z0-9])" + AK + r"(?![0-9])", text or ""))

# ---------------------------------------------------------------- action register
def parse_register(path=None):
    """Rows are classified by field count, never by the section they sit in (a hand-kept register has rows under the wrong heading)."""
    text = read(path or C.REGISTER)
    header = []
    for l in text.split("\n"):
        if l.startswith("## "): break
        header.append(l)
    rows, unparsed = [], []
    cur = None   # (lineno, text, joined_count)
    lines = text.split("\n")
    for i, raw in enumerate(lines, 1):
        l = raw.rstrip()
        if re.match(r"^\|\s*(?:" + P + r"|D)\d+\s*\|", l):
            if cur: rows.append(cur)
            cur = [i, l, 0]
        elif l.startswith("|") or l.startswith("#") or not l.strip():
            if cur: rows.append(cur)
            cur = None
        elif cur:   # continuation of a row split by a control character (a Windows path whose backslash-letter pair became one)
            cur[1] += " " + l; cur[2] += 1
        elif re.search(r"\b" + AK + r"\b", l) and "|" in l:
            unparsed.append((i, clean(l), "line outside any row"))
    if cur: rows.append(cur)
    actions, done_d, dropped = [], [], []
    for ln, l, joined in rows:
        body = l.strip()
        body = body[1:] if body.startswith("|") else body
        body = body[:-1] if body.endswith("|") else body
        parts = [clean(x) for x in body.split("|")]
        aid = parts[0]
        if re.match(r"D\d+$", aid) and len(parts) == 5:
            done_d.append(dict(id=aid, asked=parts[1], request=parts[2], done_in=parts[3], proof=parts[4], line=ln)); continue
        if len(parts) == 4:
            dropped.append(dict(id=aid, asked=parts[1], request=parts[2], why=parts[3], line=ln)); continue
        if len(parts) < 7:
            unparsed.append((ln, cut(clean(l), 300), f"{len(parts)} fields, 7 expected")); continue
        notes = " | ".join(parts[6:]) if len(parts) > 7 else parts[6]
        a = dict(id=aid, asked=parts[1], request=parts[2], status=parts[3], owner=parts[4], when=parts[5], notes=notes,
                 line=ln, repaired=[])
        if joined: a["repaired"].append(f"row was split over {joined + 1} lines (control character in a path); joined")
        if len(parts) > 7: a["repaired"].append(f"{len(parts)} fields; the extra '|' kept inside the notes")
        if not re.match(AK + "$", aid): unparsed.append((ln, cut(clean(l), 300), f"number is not {C.PREFIX}<n>")); continue
        actions.append(a)
    return header, actions, done_d, dropped, unparsed

def finished(status):
    """Done or dropped in the register: published (5) or gone; the updater writes nothing for it."""
    return status.lower().startswith(("done", "dropped"))

CELL_BAD = re.compile(r"[\x00-\x1f\x7f]")

def check_register_cell(value, label=""):
    """Refuse newlines or control characters inside a register table cell (prevents split rows)."""
    s = "" if value is None else str(value)
    if CELL_BAD.search(s):
        who = f" ({label})" if label else ""
        raise ValueError(f"register cell{who} contains a newline or control character")
    return s

def published_builds(text=None, path=None, pattern=None):
    """Return {build_num: sha_or_empty} for every published build in BL_PUBLISHED_FILE (ignoring 9000+ test runs)."""
    if text is None:
        text = read(path or os.environ.get("BL_PUBLISHED_FILE") or os.path.join(HOME, "TAKEOVER.md"))
    pat = pattern or os.environ.get("BL_PUBLISHED_RE") or r"PUBLISHED build (\d+)"
    out = {}
    for line in text.split("\n"):
        for m in re.finditer(pat, line):
            b = int(m.group(1))
            if b >= 9000: continue
            sm = re.search(r"(?:\s*=\s*|\s*\()([0-9a-f]{7,40})\b", line[m.end():])
            out[b] = sm.group(1) if sm else out.get(b, "")
    return out

def register_behind_evidence(actions, land_done, pubs, land_queue=None):
    """Open register actions whose branch is in a published build or whose status names a published build.
    Skips actions with a newer branch waiting in land_queue, actions in 'In check' (awaiting/holding a window verdict),
    and 'In progress' rows that explicitly acknowledge a partial/published earlier slice."""
    pub_set = set(pubs)
    if not pub_set: return []
    inb = {}
    for x in land_done:
        if x.get("merged") in pub_set:
            inb.setdefault(x["merged"], set()).update(x.get("actions") or ())
    queued_now = set()
    for x in (land_queue or ()):
        if not x.get("note"):
            queued_now.update(x.get("actions") or ())
    ack_re = re.compile(r"\bpart(?:ial|ly)\b|\bpackage \d+ of \d+\b|\bpublished in build \d+\b|\bin build \d+\b", re.I)
    findings = []
    for a in sorted(actions, key=lambda x: anum(x["id"])):
        if finished(a.get("status", "")): continue
        aid = a["id"]
        st = a.get("status", "")
        stl = st.lower()
        if stl.startswith(("standing", "in force", "in check")): continue
        if aid in queued_now: continue
        in_pubs = sorted(n for n in pub_set if aid in inb.get(n, ()))
        if in_pubs:
            if stl.startswith("built") or not ack_re.search(st):
                findings.append((aid, f"branch merged in published build {', '.join(map(str, in_pubs))} but register status is '{cut(st, 60)}'"))
            continue
        named = sorted(n for n in pub_set if re.search(r"(?<!part )(?<!partly )\bin (?:published )?build " + str(n) + r"\b", st, re.I))
        if named and not re.search(r"\bpart(?:ial|ly)\b", st, re.I):
            findings.append((aid, f"register status names published build {', '.join(map(str, named))} while row is still open ('{cut(st, 60)}')"))
    return findings

# ---------------------------------------------------------------- schedule, land queue, jobs
def slot_build(slot):
    """Schedule slot -> first build number in it: '158+' -> 158, '162-165' -> 162, 'before 156' -> 156,
    '157 (moved up ...)' -> 157, 'next line commit' -> None."""
    m = re.search(r"\d{3}", slot)
    return int(m[0]) if m else None

def parse_schedule(path=None):
    rows = []
    for l in read(path or C.home_file("BL_SCHEDULE_FILE", "SCHEDULE.md")).split("\n"):
        if not re.match(r"^\|[^|]*\|\s*U\d+\s*\|", l): continue
        c = [clean(x) for x in l.strip().strip("|").split("|")]
        if len(c) < 10: continue
        r = dict(slot=c[0], u=c[1], concern=c[2], package=c[3], size=c[4], builder=c[5], depends=c[6], guard=c[7],
                 ruling=c[8], state=c[9], build=slot_build(c[0]))
        r["actions"] = sorted(set(re.findall(r"\b" + AK + r"\b", c[2] + " " + c[3])), key=anum)
        rows.append(r)
    return rows

def land_lines(text):
    """Land-queue lines with the actions each names; '#' lines are the queue's own notes, not branches."""
    out = []
    for l in text.split("\n"):
        l = clean(l)
        if not l: continue
        # an action is named only as A<n> followed by a space/punctuation and not part of 'A1/A2 change ...'
        acts = set(re.findall(r"(?<![\w/])" + P + r"(\d+)(?![\w/])", l))
        # a slash-joined list ('A62/A3/A121 | branch ...', 'A141/A142 code atlas') names each action: it is the first field
        # of the line or is followed by a space or colon; ids inside a branch path (claude/a62-x) stay refused
        for m in re.finditer(r"(?:^|(?<=\s))(" + P + r"\d+(?:/" + P + r"\d+)+)(?=[\s:|,;]|$)", l):
            acts |= set(re.findall(P + r"(\d+)", m[1]))
        mb = re.search(r"merged in (?:the )?build (\d+)|in main by build (\d+)", l)
        out.append(dict(text=l, actions={C.PREFIX + x for x in acts}, merged=int(mb[1] or mb[2]) if mb else None, note=l.startswith("#")))
    return out

def parse_land(path):
    return land_lines(read(path))

def planned_build_label(bucket):
    """Map a build-plan.txt bucket ('build 172', 'future') to its tracker label ('build-172', 'build-future')."""
    b = (bucket or "").strip().lower()
    m = re.fullmatch(r"build\s+(\d+)", b)
    if m: return f"build-{m.group(1)}"
    if b == "future": return "build-future"
    return ""

def parse_plan(path=None):
    """Parse build-plan.txt -> {action_id: 'build-<N>' | 'build-future'} (tooling/other buckets omitted)."""
    p = path or os.environ.get("BL_PLAN") or os.path.join(DATA, "build-plan.txt")
    out = {}
    for l in read(p).split("\n"):
        if l.startswith("#") or "|" not in l: continue
        k, _, acts = [x.strip() for x in l.split("|", 2)]
        lab = planned_build_label(k)
        if not lab: continue
        for x in acts.split():
            if x not in out: out[x] = lab
    return out

def branch_sha(text):
    m = re.search(r"\b((?:" + BP + r"|server|" + re.escape(C.PC2) + r")/[\w./-]+)", text)
    if not m: return "", ""
    s = re.search(r"\b[0-9a-f]{7,40}\b", text[m.end():])
    return m[1].rstrip("."), (s[0] if s else "")

def resolve_brief_path(path):
    """Resolve a brief path (including Git Bash /d/... paths and briefs moved from job-queue/ into job-queue/started/)."""
    m = re.match(r"^/([a-zA-Z])/(.*)$", path or "")   # a Git Bash path /c/... -> C:/...
    if m and os.name == "nt": path = m[1].upper() + ":/" + m[2]
    if not path: return ""
    if os.path.isfile(path): return path
    d, bn = os.path.dirname(path), os.path.basename(path)
    for cand in (os.path.join(d, "started", bn), path + ".failed"):
        if os.path.isfile(cand): return cand
    return ""

def brief_actions(path):
    """Action numbers a job's brief names in its queue header, title line or '- A<n>:' items (one job may settle several actions)."""
    path = resolve_brief_path(path)
    if not path: return set()
    lines = read(path).splitlines()
    found = set()
    first = lines[0] if lines else ""
    qm = re.search(r"\baction=([^\s>]+)", first) if first.startswith("<!--") else None
    if qm: found |= action_ids(qm[1])
    # side-check briefs (parallel review / tests) belong to their queue action only, not to the action mentioned in the title
    if any(l.startswith(("# Review of ", "# Tests for ")) for l in lines[:3]):
        return found
    for l in lines[:8]:
        if l.startswith("#") or l.startswith("JOB "): found |= action_ids(l)
    for l in lines:
        m = re.match(r"^- (" + AK + r"):", l)
        if m: found.add(m[1])
    return found

def norm(a): return re.sub("^" + BP.lower() + "/", "", (a or "").lower())
def same_job(a, b):
    """settle.py's matching rule: names match when one contains the other (the branch prefix ignored)."""
    a, b = norm(a), norm(b)
    return bool(a and b and (a == b or a in b or b in a))

def jobs_from(jobs_text, running_text, brief=brief_actions):
    """jobs.tsv rows + running.tsv rows -> one list. A job runs NOW only if running.tsv lists it (jobs.tsv's state can
    stay 'running' after a crash). A server job is 'x' (kind astra) in jobs.tsv and 'astra-x' in running.tsv."""
    live = []
    for l in running_text.split("\n")[1:]:
        c = l.split(",")
        if len(c) >= 5 and c[2].strip(): live.append(dict(seen=c[0], machine=c[1].strip(), name=c[2].strip(), started=c[3].strip(), action=c[4].strip()))
    live_names = {x["name"] for x in live}
    jobs = []
    for l in jobs_text.split("\n"):
        c = l.split("\t")
        if len(c) >= 8 and re.match(r"\d{4}-", c[0]):
            j = dict(started=c[0], machine=c[1], kind=c[2], name=c[3], action=c[4].strip(), base=c[5], brief=c[6], state=c[7].strip())
            full = f'{j["kind"]}-{j["name"]}'
            j["live_name"] = j["name"] if j["name"] in live_names else (full if full in live_names else "")
            j["running"] = bool(j["live_name"])
            j["actions"] = (action_ids(j["action"]) | brief(j.get("brief", "")))
            jobs.append(j)
    known = {j["live_name"] for j in jobs if j["live_name"]}
    for x in live:   # live jobs not started by job.sh
        if x["name"] not in known:
            jobs.append(dict(started=x["started"], machine=x["machine"], kind="not from job.sh", name=x["name"], live_name=x["name"],
                             action=x["action"], base="", brief="", state="running", running=True, actions=action_ids(x["action"])))
    return jobs

def parse_jobs(data=None):
    data = data or DATA
    return jobs_from(read(os.path.join(data, "jobs.tsv")), read(os.path.join(data, "running.tsv")))

# ---------------------------------------------------------------- the rule
RULED = re.compile(r"\bruled\b|\bruling\b|design note|\bspec\b|\bUI spec\b|\bspecification\b", re.I)

def ruled(a, sched):
    return bool(RULED.search(a.get("notes", "")) or any(re.search(r"ruled|design note|spec", r["ruling"], re.I) for r in sched if a["id"] in r["actions"]))

def action_of(issue):
    m = re.match("(" + AK + "):", issue.get("title", ""))
    return m[1] if m else ""

def own_issues(issues):
    """A<n> -> the action's OWN issue: the oldest issue whose title starts 'A<n>:' (closed ones count: a closed own
    issue is still the action's; findings filed later under the number are not). apply.py and reconcile.py use this rule."""
    own = {}
    for i in sorted(issues, key=lambda i: i.get("created_at", "")):
        a = action_of(i)
        if a: own.setdefault(a, i)
    return own

def recent(issue, now, grace_h=GRACE_H):
    try:
        return (now - datetime.fromisoformat(issue["updated_at"].replace("Z", "+00:00"))).total_seconds() < grace_h * 3600
    except Exception: return False

def holder(issue, jobs, now, covering=(), grace_h=GRACE_H):
    """THE in-progress rule (stage.py and settle.py both call it). Returns (name, job or None) of who holds the issue now,
    or ('', None). covering = the live jobs whose brief covers the issue's action (empty for issues that are not an
    action's own). Order: the current assignee if it is a live job covering it (so two jobs on one action do not flap);
    else the newest covering live job; else the assignee if it is any live job; else a hand claim (an assignee that is
    no job ever recorded) updated in the last grace_h hours. An ended job's claim holds nothing."""
    live = [j for j in jobs if j["running"]]
    cur = (issue.get("assignee") or "") if issue.get("status") == "in_progress" else ""
    for j in covering:
        if cur and same_job(cur, j["live_name"]): return cur, j
    if covering:
        j = sorted(covering, key=lambda j: j.get("started", ""))[-1]
        return j["live_name"], j
    if cur:
        for j in live:
            if same_job(cur, j["live_name"]): return cur, j
        known = {norm(j["name"]) for j in jobs} | {norm(j.get("live_name")) for j in jobs if j.get("live_name")} | {norm(f'{j.get("kind")}-{j["name"]}') for j in jobs}
        if norm(cur) not in known and recent(issue, now, grace_h): return cur, None
    return "", None

def stage_of(a, issue, jobs, land, sched, now, grace_h=GRACE_H):
    """-> dict(label, holder, job, land, last) for an open register action a and its own issue."""
    aid = a["id"]
    covering = [j for j in jobs if j["running"] and aid in j["actions"]]
    name, job = holder(issue, jobs, now, covering, grace_h) if issue.get("status") != "closed" else ("", None)
    lines = [x for x in land if aid in x["actions"] and not x.get("note")]
    ended = [j for j in jobs if not j["running"] and j.get("state") != "FAILED-TO-START" and aid in j["actions"]]
    if lines: label = "stage-built"
    elif name: label = "stage-building"
    elif ended: label = "stage-worked-on"
    elif ruled(a, sched): label = "stage-designed"
    else: label = "stage-asked"
    last = sorted(ended, key=lambda j: j.get("started", ""))[-1] if ended else None
    return dict(label=label, holder=name, job=job, land=lines[-1] if lines else None, last=last)

def comment_for(st):
    """The note written on a transition; the page shows the part after 'stage: <word>, ' as the action's 'now' text."""
    word = st["label"][6:]
    h = st["holder"]; j = st["job"]
    who = (f'{h} on {j["machine"]} since {j["started"][11:16]}' if j and j.get("started") else (f"{h} on {j['machine']}" if j else f"{h} (claimed by hand)")) if h else ""
    if st["label"] == "stage-built":
        b, s = branch_sha(st["land"]["text"])
        txt = f"stage: built, {b or cut(st['land']['text'], 80)}" + (f" @ {s}" if s else "") + " in the land queue"
        return txt + (f"; {who} still running" if who else "")
    if st["label"] == "stage-building": return f"stage: building, {who}"
    if st["label"] == "stage-worked-on":
        l = st["last"]; return f"stage: worked-on, last job {l['name']} on {l['machine']} ended; nothing in the land queue"
    return f"stage: {word}"

def plan(actions, issues, jobs, land, sched, now, grace_h=GRACE_H, build_plan=None):
    """-> list of changes, one per issue whose tracker state differs from the rule. A change: id, action, label (wanted),
    old (labels to remove), add_labels (labels to add), status (new status or None), assignee (new or None), comment
    (or None), first (no stage label before). Writes: status only in_progress <-> open (blocked and closed are never
    touched by status; the one exception: an action the register calls Done or dropped has its issue closed and its
    stage label removed; published actions keep their build-* label), the stage label, the planned build-* label,
    the assignee while in progress, one comment on a real transition (not when an issue is first labelled asked/designed)."""
    own = own_issues(issues)
    out = []
    for a in actions:
        i = own.get(a["id"])
        if not i: continue
        if finished(a["status"]):   # Done or dropped in the register: the issue is closed and carries no stage label
            have = [l for l in (i.get("labels") or []) if l in LABELS]
            if i["status"] != "closed" or have:
                out.append(dict(id=i["id"], action=a["id"], label="stage-published", old=have, add=False, add_labels=[],
                                status=None if i["status"] == "closed" else "closed", assignee=None,
                                comment=None if i["status"] == "closed" else "stage: closed, the register says: " + cut(a["status"], 80),
                                first=False, stage=None, build_label=None))
            continue
        st = stage_of(a, i, jobs, land, sched, now, grace_h)
        labels = i.get("labels") or []
        have = [l for l in labels if l in LABELS]
        cur_label = have[0] if len(have) == 1 else None
        status = assignee = None
        if i["status"] != "closed":
            if st["holder"]:
                if i["status"] != "in_progress": status = "in_progress"
                if (i.get("assignee") or "") != st["holder"]: assignee = st["holder"]
            elif i["status"] == "in_progress":
                status = "open"
                if i.get("assignee"): assignee = ""
        held_before = (i.get("assignee") or "") if i["status"] == "in_progress" else ""
        label_change = cur_label != st["label"]
        holder_change = bool(st["holder"]) and held_before != st["holder"]
        want_build = build_plan.get(a["id"], "") if build_plan else ""
        have_build = [l for l in labels if l.startswith("build-")]
        build_add = [want_build] if want_build and want_build not in have_build else []
        build_old = [l for l in have_build if l != want_build] if want_build else []
        build_change = bool(build_add or build_old)
        if not (label_change or status or assignee is not None or build_change): continue
        first = not have
        comment = None
        if (label_change and not (first and st["label"] in ("stage-asked", "stage-designed"))) or holder_change:
            comment = comment_for(st)
        stage_add = [st["label"]] if (label_change or len(have) != 1) else []
        out.append(dict(id=i["id"], action=a["id"], label=st["label"],
                        old=[l for l in have if l != st["label"]] + build_old,
                        add=bool(stage_add), add_labels=stage_add + build_add,
                        status=status, assignee=assignee, comment=comment, first=first,
                        stage=st, build_label=want_build or None))
    return out

def utcnow(): return datetime.now(timezone.utc)
