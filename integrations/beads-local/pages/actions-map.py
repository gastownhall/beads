#!/usr/bin/env python3
"""actions-map.py: writes actions-map.html into the data folder (BL_DATA).

Open actions with a five-stage bar, curves to the build each is scheduled for, the history of finished actions and
jobs, and a detail panel per action. Everything comes from local files: the action register (BL_REGISTER), SCHEDULE.md,
DECISIONS-REGISTER.md, TAKEOVER.md and OWNER-QUESTIONS.md in BL_HOME (each optional; BL_SCHEDULE_FILE, BL_DECISIONS_FILE,
BL_TAKEOVER_FILE, BL_QUESTIONS_FILE name another file), land-queue*.txt in BL_OUT, jobs.tsv, running.tsv and action-why.json in BL_DATA (the
"why" sidecar: hand edits are kept, missing open actions are added with an empty "why").
The page is the one tabbed page: this file parses and renders the Actions and History blocks,
tabs.py puts them in the page with the Builds, Machines, Jobs and Health tabs (see tabs.py).
Run: python actions-map.py [--dump FILE]   (--dump writes the parsed open actions as JSON, for writing the "why" file)
"""
import html, json, os, re, sys
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))   # the page modules
sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "scripts"))
import blconfig as C   # settings: config/README.md
DATA, OUT, HOME = C.DATA, C.OUT, C.HOME
TAKEOVER = C.home_file("BL_TAKEOVER_FILE", "TAKEOVER.md")
YEAR = int(os.environ.get("BL_YEAR") or datetime.now().year)   # the registers write dates without a year
NOW = datetime.now()
WHY_FILE = os.path.join(DATA, "action-why.json")
CTRL = re.compile(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
import stagerule   # the register, schedule, land-queue and job parsers and the stage rule (shared with scripts/stage.py)
from stagerule import read, clean, cut, slot_build, brief_actions, LABEL_STAGE

def esc(x): return html.escape(str(x), quote=True)

# ---------------------------------------------------------------- published build
def published_build():
    t = read(TAKEOVER)
    n = [int(x) for x in re.findall(r"[Pp]ublished build (\d+)|PUBLISHED build (\d+)", t) for x in x if x]   # the highest, wherever its line sits
    return max(n) if n else 0
sys.path.insert(0, HERE)
try:
    import build_times
    BT = build_times.collect(OUT, TAKEOVER, os.path.join(DATA, "build-times.json"), NOW)
except Exception as e:   # the page still generates; every time is then missing
    print(f"build_times: failed ({e}); no times shown", file=sys.stderr)
    BT = dict(builds={}, running=None, typical_cut=None, typical_gap=None, now=NOW)
BTB = BT["builds"]
# several builds can be published: the highest with a recorded publish wins over an older "last published" line
PUB = max([published_build()] + [n for n, b in BTB.items() if b.get("publish")])
ALLPUBS = sorted({PUB} | {n for n, b in BTB.items() if b.get("publish")})   # every published build
RUN = BT["running"]["build"] if BT["running"] else None

# ---------------------------------------------------------------- action register
def parse_register(): return stagerule.parse_register()

# ---------------------------------------------------------------- classification
def classify(a):
    """kind: done | open; flag: waiting | deferred | blocked | standing | '' (statuses that are not progress)."""
    s = a["status"].lower(); n = a["notes"].lower(); wh = a.get("when", "").lower()
    if s.startswith("done"): return "done", ""
    if s.startswith("dropped"): return "dropped", ""
    if "waiting on owner" in s or "owner to read" in s: return "open", "waiting"
    if s.startswith("deferred"): return "open", "deferred"
    if s.startswith("blocked"): return "open", "blocked"
    if s.startswith("standing"): return "open", "standing"
    if wh.startswith("waiting on the owner"): return "open", "waiting"
    if wh.startswith("deferred"): return "open", "deferred"
    if wh.startswith(("standing", "continuing", "pilot", "in force", "now (standing", "today (tooling")): return "open", "standing"
    if s.startswith("not started") and re.search(r"(deferred|paused) by the owner|the owner deferred", n): return "open", "deferred"
    return "open", ""

DATE_MARK = re.compile(r"\*\*\s*(\d{1,2} (?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) \d\d:\d\d)(?: sweep[^*]*)?:?\s*\*\*:?|(?<![\w*])(\d{1,2} (?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) \d\d:\d\d)(?::|(?= (?:[A-Z]{4,}|owner\b)))")
def entries(notes):
    """Split notes into dated entries, newest first. The undated start comes last."""
    out = []; last = 0; label = None
    for m in DATE_MARK.finditer(notes):
        seg = notes[last:m.start()].strip()
        if seg or label: out.append((label, seg))
        label = m[1] or m[2]; last = m.end()
    seg = notes[last:].strip()
    if seg or label: out.append((label, seg))
    first = [e for e in out if e[0] is None]; dated = [e for e in out if e[0] is not None]
    def key(e):
        try: return datetime.strptime(f"{YEAR} " + e[0], "%Y %d %b %H:%M")
        except ValueError: return datetime.min
    dated.sort(key=key, reverse=True)
    return dated + first

def build_nums(s):
    nums = []
    for m in re.finditer(r"\bbuilds?\s+(\d{3})(?:\s*(?:or|and|-|to)\s*(\d{3}))?", s, re.I):
        nums.append(int(m[1]))
        if m[2]: nums.append(int(m[2]))
    return nums

# ---------------------------------------------------------------- schedule, land queue, jobs, decisions
def parse_schedule(): return stagerule.parse_schedule()
def parse_land(name): return stagerule.parse_land(os.path.join(OUT, name))
def parse_jobs(): return stagerule.parse_jobs(DATA)

def parse_decisions():
    out = []; section = ""
    for l in read(C.home_file("BL_DECISIONS_FILE", "DECISIONS-REGISTER.md")).split("\n"):
        if l.startswith("#"): section = l.strip("# ").strip(); continue
        if not re.match(r"^\|\s*[A-Z]+\d+\s*\|", l): continue
        c = [clean(x) for x in l.strip().strip("|").split("|")]
        if len(c) < 5: continue
        text = " ".join(c[1:])
        out.append(dict(id=c[0], date=c[1], decision=c[2], status=c[3], evidence=" | ".join(c[4:]), section=section,
                        mentions=set(re.findall(r"\bA\d+\b", text))))
    return out

# ---------------------------------------------------------------- derive
STAGES = ["Asked", "Designed or ruled", "Building", "Built, waiting to merge", "In a published build"]
SNAP = os.path.join(DATA, "snapshot", "issues.json")
SNAP_STALE_SEC = int(os.environ.get("BL_SNAP_STALE_SEC", "2700"))   # an older snapshot is not shown as the live stage (a sync cycle takes up to ~20 min: 45 min = two missed cycles)

def load_tracker():
    """The tracker as the last sync round left it (apply.py writes snapshot/issues.json right after stage.py):
    A<n> -> the action's own issue (stagerule.own_issues), and the snapshot's age in seconds (None when unreadable)."""
    try:
        issues = json.loads(read(SNAP)); age = (NOW - datetime.fromtimestamp(os.path.getmtime(SNAP))).total_seconds()
    except (OSError, ValueError): return {}, None
    return stagerule.own_issues(issues), age
TRACK, SNAP_AGE = load_tracker()
try:   # what each action waits for: blocks dependencies in the tracker (scripts/deps.py)
    sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "scripts")); import deps as _deps
    WAITS = _deps.waits(json.loads(read(SNAP)))
except Exception: WAITS = {}
BYID = {}   # A<n> -> derived action, filled when the page is built
TRACK_FRESH = SNAP_AGE is not None and SNAP_AGE <= SNAP_STALE_SEC

MISMATCH = []   # tracker label vs land queue / register: shown on the Health tab, not on the row
def derive(a, sched, land, jobs, decisions):
    aid = a["id"]
    a["kind"], a["flag"] = classify(a)
    a["entries"] = entries(a["notes"])
    a["sched"] = [r for r in sched if aid in r["actions"]]
    a["land"] = [x for x in land["wait"] if aid in x["actions"] and not x.get("note")]   # '#' lines are notes
    a["landed"] = [x for x in land["done"] if aid in x["actions"]]
    a["jobs"] = [j for j in jobs if aid in j.get("actions", {j["action"]})]   # a job covers every action its brief names
    # ids the row cites (P19, W14, D6 ...): not L (jobs), not U (schedule rows), not "the P1 brief" (package labels)
    # BL_CITE_NOT_AFTER: a word after which (and one space) an id is not a citation (e.g. a package number written after an action key)
    _nb = os.environ.get("BL_CITE_NOT_AFTER"); _nb = f"(?<!{re.escape(_nb)} )" if _nb else ""
    cited = {m[1] for m in re.finditer(r"(?<!the )" + _nb + r"\b([B-KM-TV-Z]\d{1,2})\b(?![.\d])(?! brief| measurements)", a["notes"] + " " + a["request"])}
    a["decisions"] = [d for d in decisions if aid in d["mentions"] or d["id"] in cited]
    # stage: a reflection of the tracker, never derived here. scripts/stage.py writes one stage-* label, the status,
    # the assignee and a "stage: <word>, <what>" comment; done rows are 5 from the register. Stale or missing -> 0, grey.
    t = TRACK.get(aid) or {}
    lab = [l for l in (t.get("labels") or []) if l in LABEL_STAGE]
    note = ""; a["now"] = ""; a["issue"] = t.get("id", "")
    if a["kind"] == "done": st = 5
    elif not TRACK_FRESH or len(lab) != 1: st = 0; note = "status not read yet (the tracker sync has not run for it)"
    else:
        st = LABEL_STAGE[lab[0]]
        if lab[0] == "stage-worked-on": note = "" if (a.get("status") or "").lower().startswith("in check") else "last job stopped unfinished"
        # safety net (COMPLETED-VIEW-DESIGN 5): before calling a job unfinished, a waiting land-queue line holding the
        # last job's branch, or a register status that starts "Built", means it is built and waits for the train
        if lab[0] == "stage-worked-on":
            lastj = max(a["jobs"], key=lambda j: j.get("started") or "") if a["jobs"] else None
            inq = any(not lastj or stagerule.same_job(lastj["name"], stagerule.branch_sha(x["text"])[0]) or stagerule.same_job(lastj["name"], x["text"]) for x in a["land"])
            _st_txt = a.get("status") or ""
            _wait_built = a.get("flag") != "standing" and _st_txt.startswith(("Built, waiting", "Built ("))
            if inq or _wait_built:
                st_over = True
            else: st_over = False
        else: st_over = False
        sc = [c for c in (t.get("comments") or []) if (c.get("text") or "").startswith("stage: " + lab[0][6:] + ",")]
        said = sc[-1]["text"].split(", ", 1)[1] if sc else ""
        held = (t.get("assignee") or "") if t.get("status") == "in_progress" else ""
        if lab[0] == "stage-building": a["now"] = "now: " + (said if said.startswith(held) else held) if held else ""
        elif lab[0] == "stage-built": a["now"] = cut(said, 140) + (f"; now: {held}" if held and held not in said else "")
        else: a["now"] = said
        if st_over:
            st, note, a["now"], a["train"] = 4, "", "", True
            MISMATCH.append(f"{aid}: tracker says {lab[0]}, but it is built and waits for the train (land queue or register status)")
    a["stage"], a["stage_note"] = st, note
    # partly in a published build
    parts = set()
    for m in re.finditer(r"part(?:ly)? in (?:published )?build (\d{3})|partial[^.]{0,20}?build (\d{3})|PARTIAL, published in build (\d{3})", a["status"] + " " + a["notes"], re.I):
        parts.add(int(next(g for g in m.groups() if g)))
    a["partly"] = sorted(b for b in parts if b <= PUB)
    # target build
    a["stale"] = []
    builds, src = [], ""
    if a["kind"] == "open":
        w = build_nums(a["when"])
        fut = [b for b in w if b > PUB]
        a["stale"] += [b for b in w if b <= PUB]
        if fut:
            builds = [min(fut)] if re.search(r"\bor\b", a["when"]) else sorted(set(fut))
            src = f'register "when" field ("{a["when"]}")'
        elif a["sched"] and any(r["build"] and r["build"] > PUB for r in a["sched"]):
            bs = sorted({r["build"] for r in a["sched"] if r["build"] and r["build"] > PUB})
            builds = bs; src = "schedule row " + ", ".join(f'{r["u"]} (slot {r["slot"]})' for r in a["sched"])
        else:
            for lab, seg in a["entries"]:
                fut = [b for b in build_nums(seg) if b > PUB]
                if fut:
                    builds = [min(fut)]; src = f'notes, entry {lab or "(first, undated)"}: "{cut(seg, 120)}"'; break
        if not builds:
            src = "nothing names a future build" + (f' (register "when": "{a["when"]}")' if a["when"] else "")
    if "future (plan)" in (a["when"] or ""): builds, src = [], "build plan: future pool (after the next five builds)"
    if re.match(r"\s*(tooling|standing)", a["when"] or ""): builds, src = [], "build plan: tooling or standing rule (no build)"   # a note naming a build is not a plan
    a["builds"], a["build_src"] = builds, src
    if a["kind"] == "open":
        a["group"] = "waiting" if a["flag"] in ("waiting", "deferred") else (builds[0] if builds else ("standing" if a["flag"] == "standing" else "future" if "future (plan)" in (a["when"] or "") else "none"))
    # done build
    if a["kind"] == "done":
        m = (re.search(r"build (\d{3})", a["status"]) or re.search(r"published in build (\d{3})|[Bb]uild (\d{3}) published", a["notes"])
             or re.search(r"build (\d{3})", a["when"]))
        a["done_build"] = int(next(g for g in m.groups() if g)) if m else None
    return a

def load_all():
    header, actions, done_d, dropped, unparsed = parse_register()
    sched = parse_schedule()
    land = dict(wait=parse_land("land-queue.txt"), done=parse_land("land-queue-done.txt"))
    jobs = parse_jobs()
    decisions = parse_decisions()
    for a in actions: derive(a, sched, land, jobs, decisions)
    inb = {}
    for x in land["done"]:
        if x["merged"]: inb.setdefault(x["merged"], set()).update(x["actions"])
    cutting = {n for n in inb if n > PUB and (n == RUN or (BTB.get(n) or {}).get("cut_done"))}
    for a in actions:
        a["fell_out"] = []
        if a["kind"] != "open": continue
        for n in sorted(cutting):
            if n in a["builds"] and a["id"] not in inb[n]:
                a["builds"] = [b for b in a["builds"] if b != n]; a["fell_out"].append(n)
                a["build_src"] += f"; build {n} is being cut and none of this action's branches is merged in its line"
        a["inbuild"] = sorted(n for n in cutting if a["id"] in inb[n])
        # verdict pending: merged in a published build's line, or the status names "in build N", and the row not Done
        a["pending"] = sorted(n for n in ALLPUBS if a["id"] in inb.get(n, ()) or re.search(r"(?<!part )(?<!partly )\bin (?:published )?build " + str(n) + r"\b", a["status"], re.I))
        _recent = [n for n in a["pending"] if n in ALLPUBS[-2:]]   # older pending builds show in Completed only
        if _recent and a["group"] != "waiting": a["group"] = f"pending:{max(_recent)}"
        if a["fell_out"] and not a["builds"]:
            a["group"] = "waiting" if a["flag"] in ("waiting", "deferred") else ("standing" if a["flag"] == "standing" else "none")
    return dict(header=header, actions=actions, done_d=done_d, dropped=dropped, unparsed=unparsed, sched=sched,
                land=land, jobs=jobs, decisions=decisions, inb=inb, cutting=cutting)

if __name__ == "__main__" and "--dump" in sys.argv:
    D = load_all()
    out = [dict(id=a["id"], status=a["status"], flag=a["flag"], when=a["when"], request=a["request"], notes=a["notes"],
                sched=[(r["u"], r["concern"], r["state"]) for r in a["sched"]],
                decisions=[(d["id"], d["decision"], d["status"], d["evidence"]) for d in a["decisions"]])
           for a in D["actions"] if a["kind"] == "open"]
    with open(sys.argv[sys.argv.index("--dump") + 1], "w", encoding="utf-8") as f: json.dump(out, f, indent=1, ensure_ascii=False)
    print(len(D["actions"]), "rows;", len(out), "open;", len(D["unparsed"]), "unparsed;", len(D["done_d"]), "D rows;", len(D["dropped"]), "dropped")
    for a in D["actions"]:
        print(a["id"], "|", a["kind"], a["flag"] or "-", "| st", a["stage"], a["stage_note"], "| b", a.get("builds"), "| stale", a["stale"], "| part", a["partly"], "|", (a["build_src"] or "")[:70], "|", a["repaired"] and "REPAIRED" or "")
    for u in D["unparsed"]: print("UNPARSED", u)
    sys.exit(0)

# ================================================================ page
STAGE_COL = {0: "#c3c8d0", 1: "#8a94a3", 2: "#7b5ea7", 3: "#1f5fa8", 4: "#0e7c86", 5: "#1b6b3a"}
FLAG = {"waiting": ("Waiting on the owner", "#c2410c"), "deferred": ("Deferred by the owner", "#6b7280"),
        "blocked": ("Blocked", "#a4281c"), "standing": ("Standing rule", "#8b6d3f")}

def rich(s):
    """Escape register text; then show `code` and drop ** markers."""
    t = esc(s.replace("**", ""))
    return re.sub(r"`([^`]{1,200})`", r"<code>\1</code>", t)

def dshort(s):  # '2026-12-06 23:09' -> '6 Dec 23:09'
    try: d = datetime.strptime(s[:16], "%Y-%m-%d %H:%M"); return f"{d.day} {d:%b %H:%M}"
    except ValueError: return s

# who works each stage. The stage under way blinks with the worker's name in front of the bar; every stage's hover names its
# worker. The builder comes from the jobs themselves (jobs.tsv: the latest job on the action, its agent column), else from
# the register's "who" column, else "the lead's choice". Display names: BL_AGENT_NAMES ("key=Name,..."); stage roles:
# BL_STAGE_WORKERS ("1=...|2=...|3={builder} codes; ..."), {builder} standing for the job's agent.
def _pairs(v, sep):
    return {k.strip(): x.strip() for k, _, x in (p.partition("=") for p in (v or "").split(sep)) if k.strip() and x.strip()}
AGENT = _pairs(os.environ.get("BL_AGENT_NAMES"), ",")
ROLES = {1: "the owner asks", 2: "the lead designs", 3: "{builder} codes; a reviewer reviews and writes tests",
         4: "the lead merges; the server runs the proof; the checks machine runs the checks", 5: "the lead cuts and publishes the build"}
ROLES.update({int(k): v for k, v in _pairs(os.environ.get("BL_STAGE_WORKERS"), "|").items() if k.isdigit()})
_JOBS = {}
import eta as _etamod
ETA = _etamod.Estimator(DATA)   # expected finish of a running job (eta.py)
_ALLJOBS = {}   # action -> "kind-name name state" of every job filed under it
for _l in read(os.path.join(DATA, "jobs.tsv")).splitlines():
    _c = _l.split("	")
    if len(_c) >= 8:
        for _aid in stagerule.action_ids(_c[4]):
            _JOBS[_aid] = _c   # last line per action wins
            _ALLJOBS.setdefault(_aid, []).append(f"{_c[2]}-{_c[3]} {_c[3]} {_c[7].strip()}")   # every job name, for the search box
_SIZE = {}   # job-size.tsv (BL_DATA): name, size S|M|L, why; job.sh writes a line per job
for _l in read(os.path.join(DATA, "job-size.tsv")).splitlines():
    _c = _l.split("	")
    if len(_c) >= 2 and not _l.startswith("#"): _SIZE[_c[0]] = (_c[1].strip(), _c[2].strip() if len(_c) > 2 else "")
SIZE_WORD = {"S": "small", "M": "medium", "L": "large"}
# planned action sizes not yet in the tracker snapshot (action-sizes.tsv in BL_DATA: action, S|M|L, why; the snapshot catches up a round later)
_ASIZE = {}
for _l in read(os.path.join(DATA, "action-sizes.tsv")).splitlines():
    _c = _l.split("\t")
    if len(_c) >= 2 and _c[1].strip() in SIZE_WORD: _ASIZE[_c[0].strip()] = (_c[1].strip(), _c[2].strip() if len(_c) > 2 else "")
_BYNAME = {}   # a job by its name, and by kind-name (how the tracker's assignee spells it)
for _l in read(os.path.join(DATA, "jobs.tsv")).splitlines():
    _c = _l.split("	")
    if len(_c) >= 8: _BYNAME[_c[3]] = _c; _BYNAME[f"{_c[2]}-{_c[3]}"] = _c
def workers(a):
    j = _JOBS.get(a["id"])
    t = TRACK.get(a["id"]) or {}   # the tracker's holder: a live job whose brief covers this action, even if filed under another action
    _run = lambda x: bool(x) and x[7].strip() in ("started", "running")
    if t.get("status") == "in_progress" and (t.get("assignee") or "") in _BYNAME and not _run(j): j = _BYNAME[t["assignee"]]   # a live job filed under this action wins
    builder = AGENT.get(j[2], j[2]) if j else ""
    if not builder:
        o = (a.get("owner") or "").lower()
        builder = next((v for k, v in AGENT.items() if k.lower() in o), "") or os.environ.get("BL_DEFAULT_BUILDER") or "the lead's choice"
    live = bool(j) and j[7].strip() in ("started", "running")
    return {k: v.replace("{builder}", builder) for k, v in ROLES.items()}, (builder if live else ""), j

def _szof(a, j):
    lab = [l[5:] for l in ((TRACK.get(a["id"]) or {}).get("labels") or []) if l.startswith("size-")]
    return lab[0] if lab else (_SIZE.get(j[3], ("",))[0] or _ASIZE.get(a["id"], ("",))[0])

def _sizepill(a):
    """The action's size in words beside its number (Small / Medium / Large action)."""
    lab = [l[5:] for l in ((TRACK.get(a["id"]) or {}).get("labels") or []) if l.startswith("size-")]
    sz = lab[0] if lab else _ASIZE.get(a["id"], ("",))[0]
    if not sz or a.get("kind") == "done": return ""
    why = _ASIZE.get(a["id"], ("", ""))[1]
    return f'<span class="spill s{sz}" title="{SIZE_WORD[sz]}: {"under an hour" if sz == "S" else "1-3 hours" if sz == "M" else "3 hours or more"} of work left{(": " + esc(why)) if why else ""}"> {sz} · {SIZE_WORD[sz]} </span> '

# briefs waiting in the job queue (autostart.sh starts them as builder slots free up): action -> {builder, name}
import action_panel
_QUEUED_INFO = action_panel.parse_queue(os.environ.get("BL_QUEUE", os.path.join(os.environ.get("BL_DATA", "."), "job-queue")), stagerule.action_ids)
_QUEUED = {k: v["builder"] for k, v in _QUEUED_INFO.items()}

# wording for an action "in check": the machine that runs the checks, what it did, and the verdict it waits for
CHECKS_MACHINE = os.environ.get("BL_CHECKS_MACHINE") or C.PC2
CHECKED = os.environ.get("BL_CHECKED_WORDS") or "checked it"
VERDICT = os.environ.get("BL_VERDICT_WORDS") or "check verdict"

def _reassess_pending():
    """{action: 'HH:MM'} for reassessment requests not yet done (inbox/reassess/*.json)"""
    d = os.path.join(DATA, "inbox", "reassess"); out = {}
    try:
        for f in sorted(os.listdir(d)):
            if f.endswith(".json"):
                try: r = json.load(open(os.path.join(d, f), encoding="utf-8")); out[r["id"]] = r["at"][-5:]
                except (OSError, ValueError, KeyError): pass
    except OSError: pass
    return out
REASSESS = _reassess_pending()

def _being_built():
    """builds the plan marks 'being built' (a candidate is cut or proving): their actions wait for nothing more"""
    try: return {int(l.split()[1]) for l in open(os.path.join(DATA, "build-plan.txt"), encoding="utf-8") if l.startswith("build ") and "being built" in l}
    except (OSError, ValueError, IndexError): return set()
BEING_BUILT = _being_built()

def _hold_free():
    """actions whose branch waits below the train marker WITHOUT a HOLD: the train merges them, so they wait for no foundation
    (owner 10 Dec: a feature that touches no open foundation may merge; the lead lifts the HOLD after the clash test)"""
    try: t = open(os.path.join(OUT, "land-queue.txt"), encoding="utf-8").read()
    except OSError: return set()
    t = t.split("# TRAIN START", 1)[-1]
    return {m for l in t.splitlines() if l.strip() and not l.lstrip().startswith(("#", "HOLD"))
            for m in re.findall(r"\bA\d+\b", l)}
HOLD_FREE = _hold_free()

def _waitline(a):
    """'Waits for: A36 A55' (open prerequisites; one being worked on now blinks); features also wait for the open foundations."""
    fin = lambda x: x not in BYID or BYID[x]["kind"] != "open"
    pre = [b for b in WAITS.get(a["id"], []) if not fin(b)]
    chips = "".join(f'<a class="dep{" live" if workers(BYID[b])[1] else ""}" href="#{esc(b)}" title="{esc(cut(BYID[b]["request"], 90))}'
                    f'{": being worked on now" if workers(BYID[b])[1] else ""}">{esc(b)}</a>' for b in pre)
    isf = "foundation" in ((TRACK.get(a["id"]) or {}).get("labels") or [])
    fo = [x for x, i in TRACK.items() if "foundation" in (i.get("labels") or []) and not fin(x)]
    inbuild = any(b in BEING_BUILT for b in a.get("builds", []))   # already in a candidate: nothing left to wait for
    feat = (not isf and not inbuild and a["id"] not in HOLD_FREE and a.get("group") not in ("tooling", "standing") and fo and a["stage"] < 5
            and not any(k in (a.get("owner") or "").lower() for k in ("lead",)))
    if feat:
        fo = sorted(fo, key=lambda x: int(x[1:]))
        lst = "".join(f'<a class="dep{" live" if workers(BYID[x])[1] else ""}" href="#{esc(x)}" title="{esc(cut(BYID[x]["request"], 90))}">{esc(x)}</a>' for x in fo if x in BYID)
        chips += (f'<details class="fndd"><summary class="dep fnd">foundation work first ({len(fo)} open)</summary>'
                  f'<span class="muted">A feature whose files meet an open foundation waits for it (owner rules 7 and 10 Dec); one that meets none is merged by the train. '
                  f'Open foundations, the blinking ones being worked on now:</span> {lst}</details>')
    return f'<div class="l3"><span class="muted">Waits for:</span> {chips}</div>' if chips else ""

def _whoname(a):
    W, live, _ = workers(a)
    if not live and a.get("train"): return "train: " + (f"build {min(a['builds'])}" if a.get("builds") else "next build")
    return ("● " + live) if live else ("planned: " + W[3].split(" codes")[0])   # a planned builder must not read as working

def bar(a, small=False):
    st = a["stage"]; col = FLAG[a["flag"]][1] if a.get("flag") else STAGE_COL[st]
    W, live, _j = workers(a); act = st + 1 if live and st < 5 else 0
    segs = "".join(f'<i class="{"on" if k <= st else ""}{" live" if k == act else ""}" style="{f"background:{col}" if k <= st else ""}" title="{k} {STAGES[k-1]}: {esc(W.get(k, ""))}{" (working now)" if k == act else ""}"></i>' for k in range(1, 6))
    # size: the label the planner put on the action's issue (size.py, tracker db), else the job's line in job-size.tsv
    _lab = [l[5:] for l in ((TRACK.get(a["id"]) or {}).get("labels") or []) if l.startswith("size-")]
    sz, why = (_lab[0], "planned size, from the tracker") if _lab else (_SIZE.get(_j[3], ("", "")) if _j else ("", ""))
    if not sz and a["id"] in _ASIZE: sz, why = _ASIZE[a["id"]]
    szb = f'<span class="jsize s{esc(sz)}" title="{esc(SIZE_WORD.get(sz, ""))} job: {esc(why)}">{esc(sz)}</span>' if sz else ""
    if "foundation" in ((TRACK.get(a["id"]) or {}).get("labels") or []):   # owner 9 Dec: foundations first, others wait
        segs = '<span class="fnd-badge" title="foundation: other work waits until this is finished">FOUNDATION</span>' + segs
    if not act and szb and a["stage"] < 5: segs = szb + segs
    if act:
        segs = f'<span class="agent" title="{esc(_j[3])} on {esc(_j[1])} since {esc(dshort(_j[0]))}">{esc(live)}</span>{szb}' + segs
    word = FLAG[a["flag"]][0] if a.get("flag") else (f"{st} {STAGES[st-1]}" if st else "Stage unknown")   # 0: tracker not updated
    extra = ""
    if a.get("flag") and st: extra = f'<span class="muted"> (reached: {st} {esc(STAGES[st-1])})</span>'
    if a.get("stage_note"): extra += f'<span class="warn"> {esc(a["stage_note"])}</span>'
    # the status line is composed at draw time: the tracker's note was written when the stage changed and could name a job that has
    # since ended, so its frozen "still running" / "now:" clauses are dropped and the live part comes from jobs.tsv.
    parts = [x.strip() for x in (a.get("now") or "").split(";")]
    parts = [re.sub(r"^now: ", "", x) for x in parts if x and not x.endswith("still running") and not x.startswith("now: ")]
    nowtxt = "; ".join(parts)
    # plain words for a job that ended: an action whose register status starts "In check" was built and is waiting for its verdict
    if (a.get("status") or "").lower().startswith("in check"):
        nowtxt = re.sub(r"last job (\S+) on (\S+) ended; nothing in the land queue",
                        lambda m: (f"built; {m.group(1)} on {m.group(2)} {CHECKED}" if m.group(2) == CHECKS_MACHINE else f"built by {m.group(1)} on {m.group(2)}") + f" ({a['status']}); it waits for its {VERDICT}", nowtxt)
    nowtxt = re.sub(r"last job (\S+) on (\S+) ended; nothing in the land queue",
                    lambda m: f"the last job ({m.group(1)} on {m.group(2)}) ended without a branch ready to merge, so the work is unfinished and needs a new job", nowtxt)
    if re.match(r"[\w.-]+/[\w./-]+ @ [0-9a-f]{6,}", nowtxt): nowtxt = "finished on branch " + nowtxt.replace(" in the land queue", "") + "; it goes into the next build that is cut"
    if not live:   # the first words say whether anyone is on it
        ended = re.search(r"the last job \((\S+) on (\S+)\) ended without a branch", nowtxt)
        if ended: nowtxt = f"Stopped unfinished: the last job ({ended.group(1)} on {ended.group(2)}) left no branch; needs a new job"
        if a.get("train"):
            _t = re.search(r"\b(medium \w+|tier \d \w+|tests? \w+)", a.get("status") or "")
            nowtxt = f"Built and tested{' (' + _t.group(1) + ')' if _t else ''}: waits for the next train" + (f", build {min(a['builds'])}" if a.get("builds") else "")
        if a["id"] in _QUEUED: nowtxt = f"Brief written and queued for {_QUEUED[a['id']]}: it starts by itself when a slot frees" + (f"; {nowtxt}" if nowtxt and not ended else "")
        elif not nowtxt and st <= 1: nowtxt = "Not started: no job has worked on it yet"
        elif not nowtxt and st == 4: nowtxt = "Built and tested: waits for the next train"
        elif not nowtxt: nowtxt = "Nobody is on it now"
    if live and _j:
        try: _eta = ETA.finish(_j[2], _szof(a, _j), datetime.strptime(_j[0].strip(), "%Y-%m-%d %H:%M"), NOW)[1]
        except ValueError: _eta = ""
        nowtxt = f"being worked on by {live} ({SIZE_WORD.get(_szof(a, _j), 'size not given')} job {_j[3]} on {_j[1]}, since {dshort(_j[0])}{'; ' + _eta if _eta else ''})" + (f"; {nowtxt}" if nowtxt else "")
    _hr = held_reason(a, live)
    if _hr: nowtxt = re.sub(r"(?:; )?finished on branch \S+ @ \S+; it goes into the next build that is cut", "", (f"{nowtxt}; " if live and nowtxt else "")).strip("; ") ; nowtxt = (nowtxt + "; " if nowtxt else "") + _hr
    if nowtxt: extra += f'<div class="nowl{" warn" if nowtxt.startswith(("Stopped unfinished", "Held")) or "NO fix job" in nowtxt else ""}">{esc(nowtxt)}</div>'
    ticks = "".join(f'<span class="tick" title="part of it is in published build {b}">partly in build {b}</span>' for b in a.get("partly", []))
    return f'<div class="bar{" small" if small else ""}" data-stage="{st}"><span class="segs">{segs}</span><span class="bw" style="color:{col}">{esc(word)}</span>{extra}{ticks}</div>'

_QDIR = os.environ.get("BL_QUEUE") or os.path.join(DATA, "job-queue")
def _queued_fixes(aid):
    """queued (not started) non-check briefs naming this action: [(name, why-or-'')]"""
    out = []
    try: names = sorted(os.listdir(_QDIR))
    except OSError: return out
    for f in names:
        if not f.endswith(".md"): continue
        try: first = open(os.path.join(_QDIR, f), encoding="utf-8").readline()
        except OSError: continue
        m = re.search(r" action=(\S+)", first); n = re.search(r" name=(\S+)", first)
        if not m or "layer=check" in first or aid not in re.split(r"[/,]", m[1]): continue
        nm = n[1] if n else f[:-3]
        why = read(os.path.join(_QDIR, f".why-{nm}")).strip()
        why = re.sub(r"^autostart: \S+ held: ", "", why)
        out.append((nm, why))
    return out
def held_reason(a, live):
    """owner 10 Dec: a built action whose every land-queue line is HOLD is not 'waiting to merge'; say what holds it and
    where its fix stands (queued, held and why, running, or none queued)."""
    lines = a.get("land") or []
    if not lines or any(not x["text"].lstrip().startswith("HOLD") for x in lines) or a["id"] in HOLD_FREE: return ""
    segs = [x.strip() for x in lines[-1]["text"].split("|") if x.strip()]
    # what the branch is (field 3) is not why it is held; the newest dated note says why, else the description does
    notes = [x for x in segs[2:] if re.search(r"\d{1,2} Dec \d{2}:\d{2}:", x)]
    why = notes[-1] if notes else (segs[2] if len(segs) > 2 else "held by the lead")
    why = re.sub(r"^(?:lead|audit(?:-2)?|owner)?\s*\d{1,2} Dec \d{2}:\d{2}:\s*", "", why) or why
    t = "Held, not merging yet: " + cut(why, 220)
    q = _queued_fixes(a["id"])
    if live: t += "; its fix is being worked on"
    elif q: t += "; fix " + ", ".join(f"job {n} queued" + (f" (waiting: {cut(w, 120)})" if w else ", starts when a slot frees") for n, w in q)
    else: t += "; NO fix job is queued"
    return t

def _q(a, b=None):
    """The text a search box matches (lower case): id, asked date, the full request, status, build, notes, job names."""
    return " ".join([a["id"], a.get("asked") or "", a.get("request") or "", a.get("status") or "", f"build {b}" if b else "",
                     " ".join(f"build {x}" for x in a.get("builds") or []), a.get("notes") or "", a.get("owner") or "", " ".join(_ALLJOBS.get(a["id"], []))]).lower()

def _cnt(x):
    if x.get("state") == "published" and not x["n"]: return '<span class="cnt pendc">contents not recorded</span>'
    return (f'<span class="cnt">{x["n"]} action{"s" if x["n"] != 1 else ""}' + (f' · <span class="pendc">{x["pend"]} verdict{"s" if x["pend"] != 1 else ""} pending</span>' if x.get("pend") else "") + '</span>')

def build_label(g):
    if isinstance(g, str) and g.startswith("pending:"): return f"Published in build {g[8:]}: confirm in the window"
    return "Waiting on the owner" if g == "waiting" else "Future builds (after the next five, in priority order)" if g == "future" else "Not scheduled" if g == "none" else "Standing rules and tooling (not tied to a build)" if g == "standing" else f"Build {g}"

def detail(a, why, decisions, TL, all_jobs=None, col_idx=None):
    i = a["id"]
    tgt = ", ".join(f"build {b}" for b in a.get("builds", [])) or ("waiting on the owner" if a.get("group") == "waiting" else "not scheduled")
    if a["kind"] == "done": tgt = f'done in build {a["done_build"]}' if a.get("done_build") else "done (build not stated)"
    h = [f'<h2 id="dp-title">{esc(i)}: {esc(cut(a["request"], 90))}</h2>',
         '<dl class="meta">',
         f'<dt>Asked</dt><dd>{esc(a["asked"])}' + (f' ({esc(ago(asked_date(a["asked"])))})' if asked_date(a["asked"]) else "") + f'</dd><dt>Status</dt><dd>{esc(a["status"])}</dd>',
         f'<dt>Who</dt><dd>{esc(a["owner"])}</dd><dt>Target</dt><dd>{esc(tgt)}</dd>']
    _rq = REASSESS.get(i)
    h_rea = (f'<div class="rea" data-aid="{esc(i)}">'
             + (f'<p class="muted">Reassessment asked at {esc(_rq)}: the lead checks the latest work and updates this card within a few minutes.</p>' if _rq else "")
             + '<textarea class="rw" rows="2" placeholder="What looks wrong or out of date (optional)"></textarea>'
             '<button type="button" class="rbtn">Ask for a reassessment</button> <span class="rres muted"></span></div>')
    if a["kind"] == "open" and a.get("builds"):
        lb = max(a["builds"]); e = (TL.get(lb) or {}).get("expected")
        h.append(f'<dt>Expected delivery</dt><dd>build {lb}' + (f', about {esc(tf(e, True))} (estimate from the pace of the last builds)' if e else ' (no estimate: no recorded pace)') + '</dd>')
    if a["kind"] == "done" and a.get("done_build"):
        p = (BTB.get(a["done_build"]) or {}).get("publish"); ad = asked_date(a["asked"])
        took = f'; {dur((p - ad).total_seconds()) if (p - ad).days < 1 else str((p.date() - ad.date()).days) + (" day" if (p.date() - ad.date()).days == 1 else " days")} from asked to delivered' if p and ad and p >= ad else ""
        h.append(f'<dt>Delivered</dt><dd>build {a["done_build"]}' + (f', published {esc(tf(p, True))}{esc(took)}' if p else " (publish time not recorded)") + '</dd>')
    if a.get("fell_out"):
        h.append(f'<dt>Not in build</dt><dd>{", ".join(map(str, a["fell_out"]))}: being cut, and none of this action\'s branches is merged in its line; needs a new target</dd>')
    if a["kind"] == "open":
        h.append(f'<dt>Build taken from</dt><dd>{esc(a["build_src"])}</dd>')
        if a["stale"]: h.append(f'<dt>Earlier target</dt><dd>build {", ".join(map(str, a["stale"]))} (already published; not counted as the target)</dd>')
    h.append(f'<dt>Register line</dt><dd>{a["line"]}' + (f' ({esc("; ".join(a["repaired"]))})' if a["repaired"] else "") + "</dd></dl>" + h_rea)
    h.append(bar(a))
    h.append(action_panel.stage_steps_html(sys.modules[__name__], a, all_jobs or [], col_idx or {}, _QUEUED_INFO, TL))
    h.append('<h3>What the owner asked</h3>' + f'<p class="ask">{rich(a["request"])}</p>')
    h.append('<h3>What it entails</h3>')
    h.append(action_panel.entails_html(sys.modules[__name__], a, all_jobs or [], col_idx or {}, TRACK.get(i)))
    if a["sched"]:
        h.append("<h4>Schedule rows</h4><ul>" + "".join(f'<li><b>{esc(r["u"])}</b> slot {esc(r["slot"])}: {rich(r["concern"])}. Package: {rich(r["package"])}. Builder {esc(r["builder"])}; ruling: {esc(r["ruling"])}; state: {esc(r["state"])}</li>' for r in a["sched"]) + "</ul>")
    if a["land"]:
        h.append("<h4>Built, waiting to merge (land queue)</h4><ul>" + "".join(f'<li>{rich(cut(x["text"], 400))}</li>' for x in a["land"]) + "</ul>")
    if a["landed"]:
        h.append("<h4>Merged earlier (land queue history)</h4><ul>" + "".join(f'<li>{rich(cut(x["text"], 300))}</li>' for x in a["landed"]) + "</ul>")
    h.append("<h3>Why it matters</h3>")
    w = why.get(i) or {}
    if w.get("why"): h.append(f'<p>{esc(w["why"])}</p><p class="muted">Source: {esc(w.get("source", ""))}</p>')
    elif a["kind"] == "open": h.append('<p class="muted">Not recorded yet: the lead adds it.</p>')
    else: h.append('<p class="muted">Not recorded (finished action).</p>')
    h.append("<h3>Linked decisions</h3>")
    if a["decisions"]:
        h.append("<ul>" + "".join(f'<li><b>{esc(d["id"])}</b> ({esc(d["date"])}, {esc(d["section"])}): {rich(d["decision"])} <i>Status: {rich(d["status"])}.</i> {rich(cut(d["evidence"], 300))}</li>' for d in a["decisions"]) + "</ul>")
    else: h.append('<p class="muted">No decision in DECISIONS-REGISTER.md names this action.</p>')
    return f'<template id="d-{esc(i)}">' + "".join(h) + "</template>"

def load_why(open_ids):
    """Never overwrite an entry; add missing open actions with an empty 'why'. A file that does not parse is left alone."""
    raw = read(WHY_FILE); err = ""
    if raw.strip():
        try: why = json.loads(raw)
        except ValueError as e: return {}, f"action-why.json does not parse ({e}); left untouched, no reasons shown"
        if not isinstance(why, dict): return {}, "action-why.json is not an object; left untouched"
    else: why = {}
    added = [i for i in open_ids if i not in why]
    if added:
        for i in added: why[i] = {"why": "", "source": ""}
        body = "{\n" + ",\n".join(" " + json.dumps(k) + ": " + json.dumps(v, ensure_ascii=False) for k, v in why.items()) + "\n}\n"
        tmp = WHY_FILE + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f: f.write(body)
        os.replace(tmp, WHY_FILE)
    return why, err

# ---------------------------------------------------------------- times (recorded by build_times.py; estimates labelled)
from datetime import timedelta
def tf(d, full=False):  # 01:25 today, otherwise '7 Dec 01:25'
    return f"{d:%H:%M}" if (not full and d.date() == NOW.date()) else f"{d.day} {d:%b %H:%M}"
def dur(sec): return build_times.fmt_dur(sec) if "build_times" in globals() else f"{int(sec // 60)} min"
LATE = FLAG["blocked"][1]

def timeline(builds):
    """Per build number: dict(state, line (html), tip, expected). Expected times chain build by build, never in the past."""
    T = BT["typical_cut"]; G = BT["typical_gap"]; out = {}
    prev = None; pn = None
    for n in sorted(builds):
        b = BTB.get(n) or {}
        took = (b["cut_end"] - b["cut_start"]).total_seconds() if b.get("cut_end") and b.get("cut_start") else None
        if n <= PUB or b.get("publish"):
            p = b.get("publish")
            parts = [f"published {tf(p, True)}" if p else "published (time not recorded)"] + ([f"cut took {dur(took)}"] if took else [])
            out[n] = dict(state="published", line=esc(" · ".join(parts)), tip="recorded times", expected=p)
            prev = p or prev; pn = n; continue
        anchor = max(NOW, prev) if prev else NOW
        if n == RUN and BT["running"].get("phase") == "proving":
            st = BT["running"]["start"]; el = (NOW - st).total_seconds()
            parts = [esc(f"train started {tf(st)}"), esc(f"{dur(el)} elapsed"), esc("medium proof on server")]
            exp = anchor + timedelta(seconds=T[0]) if T else None
            if exp: parts.append(esc(f"expected about {tf(exp)}"))
            out[n] = dict(state="proving", line=" · ".join(parts), tip=BT["running"].get("detail") or "active build train (train.lock)", expected=exp or NOW)
        elif n == RUN:
            st = BT["running"]["start"]; el = (NOW - st).total_seconds(); parts = [esc(f"cut started {tf(st)}"), esc(f"{dur(el)} elapsed")]
            exp = None; tip = f"cut start from cut.lock; typical cut: {T[1]}" if T else "cut start from cut.lock; no completed cut recorded, so no estimate"
            if T:
                if el <= T[0]:
                    exp = st + timedelta(seconds=T[0])
                    parts += [esc(f"about {dur(T[0] - el)} left"), esc(f"expected {tf(exp)}")]
                else:
                    parts.append(esc(f"past the usual {dur(T[0])}"))
                    if el > 1.5 * T[0]: parts.append(f'<span style="color:{LATE};font-weight:600">running late</span>')
            out[n] = dict(state="being cut", line=" · ".join(parts), tip=tip + "; estimate, publish follows the cut", expected=exp or NOW)
        elif b.get("cut_done"):
            if b.get("cut_ok"):
                parts = [f"cut finished {tf(b['cut_end'])}"] + ([f"took {dur(took)}"] if took else []) + ["not published yet"]
                out[n] = dict(state="cut finished", line=esc(" · ".join(parts)), tip="recorded times; waiting for the lead to publish", expected=max(NOW, b["cut_end"]))
            else:
                exp = NOW + timedelta(seconds=T[0]) if T else None
                parts = [f"cut finished {tf(b['cut_end'])}", "failed (" + ", ".join(b.get("failed") or ["?"]) + ")", "not published"] + ([f"expected about {tf(exp, True)}"] if exp else [])
                out[n] = dict(state="cut failed", line=esc(" · ".join(parts)), tip=("estimate: a new cut of the usual length from now; " + T[1]) if T else "recorded times", expected=exp or NOW)
        elif b.get("line_ready"):
            exp = anchor + timedelta(seconds=T[0]) if T else None
            parts = [f"line ready {tf(b['line_ready'])}"] + ([f"proof {b['proof']}"] if b.get("proof") else []) + ([f"expected about {tf(exp, True)}"] if exp else [])
            out[n] = dict(state="line ready", line=esc(" · ".join(parts)), tip=(f"estimate: the later of now and the previous build's expected publish, plus a typical cut; {T[1]}" if T else "line time from TAKEOVER.md"), expected=exp)
        else:
            steps_ = max(1, n - pn) if pn else 1   # builds 164-165 have no node but still take their time
            exp = anchor + timedelta(seconds=G[0] * steps_) if G else None
            out[n] = dict(state="planned", line=esc(f"expected about {tf(exp, True)}") if exp else "",
                          tip=(f"estimate: the later of now and the previous build's expected publish, plus the typical time between publishes ({G[1]}); "
                               "assumes work continues round the clock at the recent pace") if G else "no publish gaps recorded, so no estimate", expected=exp)
        prev = out[n]["expected"] or prev; pn = n
    return out

def asked_date(s):
    m = re.search(r"(\d{1,2}) (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)", s)
    try: return datetime.strptime(f"{YEAR} {m[1]} {m[2]}", "%Y %d %b") if m else None
    except ValueError: return None
def ago(d):
    days = (NOW.date() - d.date()).days
    return "today" if days == 0 else f"{days} day{'s' if days != 1 else ''} ago"


# ---------------------------------------------------------------- questions for the owner
QFILE = os.environ.get("BL_QUESTIONS_FILE") or os.path.join(HOME, "OWNER-QUESTIONS.md")
import answers_common   # the default-option rule and the answer listener port (answers given on the page)
QKNOWN = ["asked", "status", "action", "question", "options", "default", "blocks", "why it matters", "answer", "answered"]
def parse_questions():
    """Blocks '## Q<n>' with '- field: value' lines. Unknown fields are kept; a block without a question is kept raw.
    A missing file gives no questions."""
    text = read(QFILE); out = []
    for m in re.finditer(r"^## (Q\d+[^\n]*)\n(.*?)(?=^## |\Z)", text, re.M | re.S):
        qid = clean(m[1]); body = m[2].strip("\n"); f = {}; order = []; last = None; stray = []
        for l in body.split("\n"):
            fm = re.match(r"^\s*[-*]\s*([A-Za-z][A-Za-z ]{0,30}?)\s*:\s*(.*)$", l)
            if fm:
                k = fm[1].strip().lower(); f[k] = clean(fm[2]); order.append(k); last = k
            elif l.strip() and last and l.startswith((" ", "\t")): f[last] += " " + clean(l)
            elif l.strip(): stray.append(l)
        q = dict(id=qid, f=f, order=order, raw=body, src="file")
        q["broken"] = not f.get("question")
        q["status"] = (f.get("status") or "open").lower()
        q["date"] = asked_date(f.get("asked", ""))
        out.append(q)
    return out

QPAT = [re.compile(r"(?:owner question|question for the owner|question for him)\s*:\s*(.+?)(?=\*\*|$)", re.I),
        re.compile(r"(?:needs the owner(?: or (?:the )?lead)? to (?:decide|say|choose|pick|confirm))\s+(.+?)(?=[.;]|\*\*|$)", re.I),
        re.compile(r"\bowner to (say when|say|decide|choose|read)\b(.*?)(?=[.;]|\*\*|$)", re.I)]
def register_question(a):
    """What the row says is needed from the owner, newest entry first; None when the row has no clear question."""
    for lab, seg in a["entries"]:
        for k, pat in enumerate(QPAT):
            ms = list(pat.finditer(seg))
            if not ms: continue
            m = ms[-1]
            if k == 0: return clean(m[1]).rstrip(" .") + ("" if m[1].rstrip().endswith("?") else "?")
            if k == 1:
                w = re.sub(r"^waiting on the owner:\s*", "", a.get("when", ""), flags=re.I).strip()
                ph = clean(m[1]).rstrip(" .")
                return "Decide " + (("the " + w) if len(ph.split()) < 4 and w and w.lower().startswith(ph.split()[-1].lower()) or len(ph.split()) < 4 and w.lower().startswith("default") else ph) + "."
            return ("Say when to start it again." if m[1].lower() == "say when" else ("Read " + clean(m[2] or "the report").strip() + "." if m[1].lower() == "read" else None)) or None
    w = re.sub(r"^waiting on the owner:\s*", "", a.get("when", ""), flags=re.I).strip()
    if w and w.lower() != a.get("when", "").lower() and not re.search(r"design decision asked", w, re.I):
        if re.match(r"report to read", w, re.I): return "Read the report for this action and say if it is what you asked for."
        return "Decide the " + w.rstrip(" .") + "."
    return None

def questions_html(qs, reg, acts_ids):
    def alink(x):
        x = clean(x); ids = re.findall(r"\bA\d+\b", x)
        if not ids: return esc(x)
        return re.sub(r"\bA\d+\b", lambda m: f'<a href="#{m[0]}" class="jl">{m[0]}</a>' if m[0] in acts_ids else f'{m[0]} <span class="muted">(not in the register)</span>', esc(x))
    def asked_line(s, d):
        s2 = re.sub(r" 20\d\d$", "", s.strip())
        return f'Asked {esc(s2)}' + (f" ({esc(ago(d))})" if d else "")
    cards = []
    for q in qs:
        f = q["f"]
        if q["broken"]:
            cards.append(f'<div class="qcard"><p class="muted">{esc(q["id"])}: this block could not be read (no "question" line); shown as written in OWNER-QUESTIONS.md</p><pre class="qraw">{esc(q["raw"])}</pre></div>'); continue
        opts, dflt = answers_common.parse_options(f.get("options", ""), f.get("default", ""))
        chips = "".join(f'<button type="button" class="chip qopt{" def" if i == dflt else ""}" aria-pressed="false" data-n="{i + 1}" data-t="{esc(o)}"><span class="cl">{"Option " + str(i + 1)}{" · lead&#39;s default" if i == dflt else ""}</span> {esc(o)}</button>' for i, o in enumerate(opts))
        sm = []
        if f.get("asked"): sm.append(asked_line(f["asked"], q["date"]))
        if f.get("blocks"): sm.append("Blocks: " + alink(f["blocks"]))
        if f.get("why it matters"): sm.append("Why it matters: " + esc(f["why it matters"]))
        for k in q["order"]:
            if k not in QKNOWN: sm.append(f"{esc(k[:1].upper() + k[1:])}: {esc(f[k])}")
        sm.append(f'{esc(q["id"])}' + (f' · action {alink(f["action"])}' if f.get("action") else ""))
        qid = re.match(r"Q\d+", q["id"]); qid = qid[0] if qid else ""
        form = (f'<div class="qans"><label class="qwl">Add your own words (optional)<textarea class="qw" rows="2"></textarea></label>'
                f'<button type="button" class="qsend">Send answer</button><p class="qres" role="status" aria-live="polite"></p></div>') if qid else ""
        cards.append(f'<div class="qcard" data-qid="{esc(qid)}"><p class="qq">{rich(f["question"])}</p>' + (f'<div class="chips" role="group" aria-label="Options">{chips}</div>' if chips else "")
                     + form + "".join(f'<p class="qs">{x}</p>' for x in sm) + "</div>")
    for a, qt in reg:
        if qt: qt = qt[:1].upper() + qt[1:]
        main_ = rich(qt) if qt else f'{esc(cut(a["request"], 140))}: needs your decision'
        sm = []
        d = asked_date(a["asked"])
        sm.append(asked_line(cut(a["asked"], 50), d))
        sm.append(f'{"Deferred by you" if a["flag"] == "deferred" else "Waiting on you"} · register status: {esc(a["status"])}')
        sm.append(f'action {alink(a["id"])}' + (f': {esc(cut(a["request"], 110))}' if qt else ' · the row states no question; open the detail'))
        cards.append(f'<div class="qcard"><p class="qq">{main_}</p>' + "".join(f'<p class="qs">{x}</p>' for x in sm) + "</div>")
    return "".join(cards)

def answered_html(qs, acts_ids):
    rows = []
    for q in qs:
        f = q["f"]
        when = f.get("answered") or ""
        act = f.get("action", "")
        al = f'<a href="#{esc(act)}" class="jl">{esc(act)}</a>' if act in acts_ids else esc(act)
        rows.append(f'<tr data-q="{esc(" ".join([q["id"], str(when), str(act), f.get("question", ""), f.get("answer", "")]).lower())}"><td><b>{esc(q["id"])}</b></td><td>{esc(when) or "<span class=muted>not recorded</span>"}</td><td>{al}</td><td>{rich(f.get("question", ""))}</td><td>{rich(f.get("answer", "")) or "<span class=muted>(answer not written down)</span>"}</td></tr>')
    if not rows: return '<p class="muted">None yet.</p>'
    return '<table><tr><th>No</th><th>Answered</th><th>Action</th><th>Question</th><th>Answer</th></tr>' + "".join(rows) + "</table>"

def render(D):
    acts = D["actions"]
    op = [a for a in acts if a["kind"] == "open"]
    BYID.update({x["id"]: x for x in acts})
    dn = [a for a in acts if a["kind"] == "done"]
    why, why_err = load_why([a["id"] for a in op])
    waiting = [a for a in op if a["group"] == "waiting"]
    # build nodes
    fut = sorted({b for a in op for b in a["builds"] if b > PUB} | {r["build"] for r in D["sched"] if r["build"] and r["build"] > PUB})
    fut = sorted(set(fut) | set(D["cutting"]) | ({RUN} if RUN and RUN > PUB else set()))
    # the build cards are the five of the build plan (plus one being cut or run); other build numbers (old notes,
    # schedule rows) make no card of their own
    _plan = {int(l.split()[1]) for l in read(os.environ.get("BL_PLAN") or os.path.join(DATA, "build-plan.txt")).splitlines() if re.match(r"build \d+\b", l)}
    if _plan: fut = sorted(b for b in fut if b in _plan or b in set(D["cutting"]) or b == RUN)
    pubs = sorted({PUB} | ({PUB - 1} if (PUB - 1 in BTB and BTB[PUB - 1].get("publish")) else set()))   # the last two published
    TL = timeline(pubs + fut)
    nodes = []
    for b in pubs:   # one node per build number
        nc = len([a for a in acts if (a["kind"] == "done" and a.get("done_build") == b) or b in a.get("partly", [])])
        npd = len([a for a in op if b in a.get("pending", [])])
        nodes.append(dict(key=str(b), label=f"Build {b}", state="published", n=nc + npd, pend=npd,
                          hint="done in it or partly in it" + (", and published but nobody has confirmed these in the window yet" if npd else ""), tl=TL[b]))
    for b in fut:
        if b in D["cutting"]:
            n = len([a for a in op if b in a.get("inbuild", [])]); hint = "open actions with a branch merged in its line (what is really in it)"
        else:
            n = len([a for a in op if b in a["builds"]]); hint = "open actions aimed at it"
        nodes.append(dict(key=str(b), label=f"Build {b}", state=TL[b]["state"], n=n, hint=hint, tl=TL[b]))
    nodes.append(dict(key="waiting", label="Waiting on the owner", state="", n=len(waiting), hint="waiting on or deferred by the owner"))
    nodes.append(dict(key="standing", label="Standing and tooling", state="", n=len([a for a in op if a["group"] == "standing"]), hint="rules and tools kept going, not tied to a build"))
    nodes.append(dict(key="none", label="Not scheduled", state="", n=len([a for a in op if a["group"] == "none"]), hint="no future build named"))
    nodes.append(dict(key="future", label="Future builds", state="", n=len([a for a in op if a["group"] == "future"]), hint="build plan future pool; a new build takes the first of these"))
    # left column rows grouped
    order = [f"pending:{b}" for b in reversed(ALLPUBS)] + [b for b in fut] + ["future", "waiting", "standing", "none"]
    groups = {}
    for a in op:
        if isinstance(a["group"], int) and fut and a["group"] < min(fut): a["group"] = min(fut)   # an open action still named for a published build belongs to the next one
        groups.setdefault(a["group"], []).append(a)
    order += [g for g in groups if g not in order]   # a group no list names still shows (the page once refused to draw)
    left = []
    for g in order:
        rows = sorted(groups.get(g, []), key=lambda a: int(a["id"][1:]))
        if not rows: continue
        left.append(f'<div class="gh" data-group="{esc(g)}">{esc(build_label(g))} <span class="muted">({len(rows)})</span></div>')
        for a in rows:
            targets = [str(b) for b in a["builds"]] if g != "waiting" else ["waiting"]
            if g == "none": targets = ["none"]
            if g == "standing": targets = ["standing"]
            if isinstance(g, str) and g.startswith("pending:"): targets = [g[8:]]
            if g == "waiting" and a["builds"]: targets = ["waiting"] + [str(b) for b in a["builds"]]
            part = [str(b) for b in a["partly"] if b in pubs] + [str(b) for b in a.get("inbuild", []) if b not in a["builds"]]
            lb = max(a["builds"]) if a["builds"] else None; ex = (TL.get(lb) or {}).get("expected") if lb else None
            stale = a["stale"] + a.get("fell_out", [])
            left.append(f'<div class="arow" tabindex="0" role="button" data-id="{esc(a["id"])}" data-stage="{a["stage"]}" data-flag="{esc(a["flag"])}" '
                        f'data-q="{esc(_q(a))}" data-targets="{" ".join(targets)}" data-part="{" ".join(part)}" data-col="{FLAG[a["flag"]][1] if a["flag"] else STAGE_COL[a["stage"]]}">'
                        f'<div class="l1"><b class="aid">{esc(a["id"])}</b> {_sizepill(a)}<span class="tt">{esc(cut(a["request"], 70))}</span></div>'
                        f'<div class="l2"><span class="who{" live" if workers(a)[1] else ""}" title="register: {esc(a["owner"])}">{esc(_whoname(a))}</span>{bar(a, True)}'
                        + (f'<span class="was" title="{"not in this build, needs a new target" if a.get("fell_out") else "target build already published, not rescheduled"}">was build {"/".join(map(str, stale))}</span>' if stale and not a["builds"] else "")
                        + (f'<span class="eta" title="expected publish of build {lb} (estimate from the pace of the last builds)">&asymp; {esc(tf(ex, True))}</span>' if ex and a["stage"] >= 4
                           else f'<span class="eta muted" title="no time is shown until the work is built and waiting to merge: a target build is a plan, not a delivery">planned for build {lb}, not built yet</span>' if lb else "") + '</div>' + _waitline(a) + '</div>')
    right = "".join(f'<div class="node {"pub" if x["state"] == "published" else ""}" tabindex="0" role="button" data-key="{esc(x["key"])}" title="{esc(x["hint"])}; click to jump to these">'
                    f'<b>{esc(x["label"])}</b>' + (f'<span class="st st-{x["state"].replace(" ", "-")}">{esc(x["state"])}</span>' if x["state"] else "") +
                    _cnt(x)
                    + (f'<span class="tl" title="{esc(x["tl"]["tip"])}">{x["tl"]["line"]}</span>' if x.get("tl") and x["tl"]["line"] else "") + '</div>' for x in nodes)
    # completed mode (COMPLETED-VIEW-DESIGN 1, 4): every published build, newest first; done, pending and partly rows
    left_done, right_done, cgroups = [], [], {}
    for a in dn: cgroups.setdefault(a.get("done_build") or 0, []).append((a, "done"))
    for a in op:
        for b in a.get("pending", []): cgroups.setdefault(b, []).append((a, "pending"))
        for b in a.get("partly", []): cgroups.setdefault(b, []).append((a, "partly"))
    corder = sorted((b for b in cgroups if b), reverse=True) + ([0] if 0 in cgroups else [])
    for b in corder:
        p = (BTB.get(b) or {}).get("publish")
        left_done.append(f'<div class="gh" data-group="{b}">{"Build " + str(b) if b else "Build not stated"}' + (f' · published {esc(tf(p, True))}' if p else "") + f' <span class="muted">({len(cgroups[b])})</span></div>')
        for a, how in sorted(cgroups[b], key=lambda x: -int(x[0]["id"][1:])):
            pend = how == "pending"
            segs = "".join(f'<i class="on" style="background:#1b6b3a"></i>' for _ in range(4)) + ('<i class="hollow"></i>' if pend else '<i class="on" style="background:#1b6b3a"></i>')
            word = f"In build {b}, window verdict pending" if pend else (f"Partly in build {b}" if how == "partly" else (f"Done in build {b}" if b else "Done"))
            ad = asked_date(a["asked"] or ""); took = (p - ad).days if (p and ad) else None
            meta = f'asked {esc(a["asked"].split(",")[0])}' + (f' · took {took} day{"s" if took != 1 else ""}' if took is not None and took >= 0 else "")
            left_done.append(f'<div class="arow drow" tabindex="0" role="button" data-id="{esc(a["id"])}" data-q="{esc(_q(a, b))}" data-targets="{b}" data-pend="{int(pend)}" data-partly="{int(how == "partly")}" data-col="{"#a15c00" if pend else "#1b6b3a"}">'
                             f'<div class="l1"><b class="aid">{esc(a["id"])}</b> <span class="tt">{esc(cut(a["request"], 70))}</span>' + ('<span class="tick">partly</span>' if how == "partly" else "") + '</div>'
                             f'<div class="l2"><div class="bar small"><span class="segs">{segs}</span><span class="bw" style="color:{"#a15c00" if pend else "#1b6b3a"}">{esc(word)}</span></div><span class="eta">{meta}</span></div></div>')
    cb = [b for b in corder if b]; TLD = timeline(cb)
    for k, b in enumerate(cb):
        n = len(cgroups[b]); npd = len([1 for _, h in cgroups[b] if h == "pending"])
        right_done.append(f'<div class="node pub{" more" if k >= 10 else ""}"{" hidden" if k >= 10 else ""} tabindex="0" role="button" data-key="{b}" title="click to jump to these">'
                          f'<b>Build {b}</b><span class="st st-published">published</span>'
                          f'<span class="cnt">{n} action{"s" if n != 1 else ""}' + (f' · <span class="pendc">{npd} verdict{"s" if npd != 1 else ""} pending</span>' if npd else "") + '</span>'
                          + (f'<span class="tl">{TLD[b]["line"]}</span>' if TLD.get(b) and TLD[b]["line"] else "") + '</div>')
    if len(cb) > 10: right_done.append(f'<button type="button" id="ball" class="ball">Show all {len(cb)} builds</button>')
    # history: done grouped by build
    hist = []
    by = {}
    for a in dn: by.setdefault(a.get("done_build") or 0, []).append(a)
    for b in sorted(by, reverse=True):
        rows = sorted(by[b], key=lambda a: -int(a["id"][1:]))
        hist.append(f'<tr class="hg"><th colspan="4">{"Build " + str(b) if b else "Build not stated"} ({len(rows)})</th></tr>')
        hist += [f'<tr class="arow-h" tabindex="0" role="button" data-id="{esc(a["id"])}" data-q="{esc(_q(a, b))}" data-stage="5"><td><b>{esc(a["id"])}</b></td><td>{esc(a["asked"])}</td><td>{esc(cut(a["request"], 110))}</td><td>{esc(a["status"])}</td></tr>' for a in rows]
    dtab = "".join(f'<tr data-q="{esc(" ".join([d["id"], d["asked"], d["request"], d["done_in"]]).lower())}"><td><b>{esc(d["id"])}</b></td><td>{esc(d["asked"])}</td><td>{rich(d["request"])}</td><td>{rich(d["done_in"])}</td></tr>' for d in D["done_d"])
    drop = "".join(f'<tr data-q="{esc(" ".join([d["id"], d["asked"], d["request"], d["why"]]).lower())}"><td><b>{esc(d["id"])}</b></td><td>{esc(d["asked"])}</td><td>{rich(d["request"])}</td><td>{rich(d["why"])}</td></tr>' for d in D["dropped"])
    jobs = sorted(D["jobs"], key=lambda j: j["started"], reverse=True)
    def jact(x):
        parts = sorted(stagerule.action_ids(x), key=stagerule.anum) if x else []
        return "/".join(f'<a href="#{esc(p)}" class="jl">{esc(p)}</a>' for p in parts) if parts else esc(x or "-")
    jrows = "".join(f'<tr class="jr"><td>{esc(dshort(j["started"]))}</td><td>{esc(j["machine"])}</td><td>{esc(j["name"])}</td>'
                    f'<td>{jact(j["action"])}</td><td>{esc("running" if j["running"] else j["state"])}</td></tr>' for j in jobs)
    # bottom lists
    nowhy = [a["id"] for a in op if not (why.get(a["id"]) or {}).get("why")]
    unp = "".join(f'<li>line {ln}: {esc(why_)}: <code>{esc(t)}</code></li>' for ln, t, why_ in D["unparsed"]) or "<li>None: every action row was read.</li>"
    rep = "".join(f'<li><b>{esc(a["id"])}</b> (line {a["line"]}): {esc("; ".join(a["repaired"]))}</li>' for a in acts if a["repaired"]) or "<li>None.</li>"
    _col_idx = action_panel.load_collected_index(DATA)
    templates = "".join(detail(a, why, D["decisions"], TL, D["jobs"], _col_idx) for a in acts)
    nxt = next((TL[b]["expected"] for b in fut if TL[b]["expected"]), None)
    ntip = esc(next((TL[b]["tip"] for b in fut if TL[b]["expected"]), ""))
    # header row 1 (build block) and row 2 (working-now chips); see docs/HEADER-DESIGN.md
    st = TL[RUN]["state"] if RUN and RUN in TL else None
    sub_next = f'next publish <b>~{esc(tf(nxt))}</b>' if nxt else 'next publish <span class="muted">no estimate</span>'
    meter = ""; pill = f'<span class="pill">No build in progress</span>'; lab = "No build in progress"; tip = ntip
    if st == "being cut":
        el = (NOW - BT["running"]["start"]).total_seconds(); T = BT["typical_cut"]; tip = esc(TL[RUN]["tip"])
        late = bool(T) and el > 1.5 * T[0]
        pill = f'<span class="pill cut">Cutting {RUN}</span>' + (' <span class="late">running long</span>' if late else "")
        if T:
            mx = max(1, round(T[0] / 60)); nw = round(el / 60); pc = min(100, round(100 * el / T[0]))
            meter = (f'<span class="track" role="progressbar" aria-valuemin="0" aria-valuemax="{mx}" aria-valuenow="{nw}"><i style="width:{pc}%"></i>'
                     + (f'<u style="left:{round(100 * T[0] / el)}%"></u>' if late else "") + f'</span><span class="v">{nw} of ~{mx} min</span>')
            lab = f"Build {RUN} is being cut, {nw} of about {mx} minutes"
        else:
            meter = f'<span class="track"></span><span class="v">{esc(dur(el))}</span>'; lab = f"Build {RUN} is being cut"
    elif st == "proving":
        el = (NOW - BT["running"]["start"]).total_seconds(); tip = esc(TL[RUN]["tip"])
        pill = f'<span class="pill line">Proving {RUN}</span>'
        meter = f'<span class="v">{esc(dur(el))} on server</span>'
        lab = f"Build {RUN} is proving on the server, {dur(el)} elapsed"
    elif st in ("cut finished", "line ready"):
        pill = f'<span class="pill line">Build {RUN} cut, proving</span>'; lab = f"Build {RUN} cut, proving"
    elif st == "cut failed":
        pill = f'<span class="pill fail">Cut of {RUN} failed</span>'; lab = f"Cut of build {RUN} failed"; sub_next = "no publish estimate"
    build_html = (f'<a class="build" href="#builds" title="{tip}" aria-label="{esc(lab)}">{pill}{meter}'
                  f'<span class="sub">Published <b>{PUB}</b> · {sub_next}</span></a>')
    _lv = [(a["id"], workers(a)[1]) for a in op if workers(a)[1]]
    _jm = {}
    for j in sorted(D["jobs"], key=lambda j: j["started"]):
        if j["running"]:
            for _aid in (j.get("actions") or [j["action"]]):
                if _aid: _jm.setdefault(_aid, (j["machine"], j["started"]))
    _lv.sort(key=lambda x: str(_jm.get(x[0], ("", ""))[1] or "~"))   # started is text "YYYY-MM-DD HH:MM"
    def chip(i, w):
        m = _jm.get(i, (w, None))[0] or w
        return f'<a class="chip" href="#{esc(i)}" title="{esc(i)}: {esc(w)}"><b>{esc(i)}</b> <i>{esc(m)}</i></a>'
    nrun = sum(1 for j in D["jobs"] if j["running"])
    if _lv:
        cap = lambda k: "".join(chip(i, w) for i, w in _lv[:k]) + (f'<a class="chip more" href="#jobs" title="{esc(", ".join(f"{i} ({w})" for i, w in _lv[k:]))}">+{len(_lv) - k} more</a>' if len(_lv) > k else "")
        work_html = (f'<a class="lbl" href="#jobs">Working now ({nrun} job{"" if nrun == 1 else "s"}):</a>'
                     f'<span class="c3">{cap(3)}</span><span class="c2">{cap(2)}</span>'
                     f'<a class="lbl narrow" href="#jobs">Working now: {len(_lv)} action{"" if len(_lv) == 1 else "s"}, {nrun} job{"" if nrun == 1 else "s"}</a>')
    else:
        work_html = '<a class="lbl" href="#jobs">Working now: <b>no action</b> (only builds and proofs running)</a>'


    # questions: OWNER-QUESTIONS.md first (oldest first), then the register rows in the "Waiting on the owner" node
    allq = parse_questions()
    qopen = sorted([q for q in allq if q["status"] != "answered"], key=lambda q: (q["date"] or datetime.max))
    qans = [q for q in allq if q["status"] == "answered"]
    # deferred rows are not questions; a row an open OWNER-QUESTIONS block already asks about shows only that card
    qacts = {x for q in qopen for x in re.findall(r"\bA\d+\b", q["f"].get("action", ""))}
    reg = [(a, register_question(a)) for a in sorted(waiting, key=lambda a: int(a["id"][1:])) if a["flag"] == "waiting" and a["id"] not in qacts]
    ids = {a["id"] for a in acts}
    nq = len(qopen) + len(reg)
    if nq: qsec = (f'<h2 id="questions" style="margin-top:8px">Questions waiting for you ({nq})</h2><p class="muted">Press an option, add words if you like, then Send answer. If the page cannot reach this PC, it copies the answer for you to paste in the chat. Questions without a form: answer in the chat.</p>'
                   f'<div class="qgrid" data-port="{answers_common.PORT}">{questions_html(qopen, reg, ids)}</div>')
    else: qsec = '<h2 id="questions" style="margin-top:8px">Questions waiting for you (0)</h2><p class="muted">No questions waiting.</p>'
    try:
        with open(os.environ.get("BL_ACTIONS_MAP_OUT", os.path.join(DATA, "actions-map.html")).replace("actions-map.html", "questions-count.json"), "w", encoding="utf-8") as f: json.dump(dict(n=nq, file=len(qopen), register=len(reg), at=f"{NOW:%Y-%m-%d %H:%M}"), f)
    except OSError: pass
    counts = f'{len(op)} open, {len(waiting)} waiting on the owner, {len(dn)} done'
    F = dict(qsec=qsec, nq=nq, qans=answered_html(qans, ids), nqans=len(qans), build_html=build_html, work_html=work_html, pub=PUB, counts=esc(counts), left="".join(left), right=right, left_done="".join(left_done), right_done="".join(right_done), _ncomp=sum(len(v) for v in cgroups.values()), _allpubs=ALLPUBS,
             hist="".join(hist), dtab=dtab, drop=drop, jrows=jrows, njobs=len(jobs), unp=unp, rep=rep,
             nowhy=esc(", ".join(nowhy)) or "None.", nnowhy=len(nowhy), why_err=f'<p class="bad">{esc(why_err)}</p>' if why_err else "",
             templates=templates, legend="".join(f'<span><i style="background:{STAGE_COL[k]}"></i>{k} {esc(STAGES[k-1])}</span>' for k in range(1, 6)) +
             "".join(f'<span><i style="background:{c}"></i>{esc(w)}</span>' for w, c in FLAG.values()),
             _fut=fut, _pubs=pubs, _nopen=len(op), _ndone=len(dn))
    import tabs   # the page itself: header, tab bar and the other tabs
    page = tabs.build(sys.modules[__name__], D, F)
    # checks: every open action rendered once in section 1, each with exactly one stage
    rendered = re.findall(r'<div class="arow" [^>]*data-id="(A\d+)" data-stage="([0-5])"', page)
    assert len(rendered) == len(op) and len({r[0] for r in rendered}) == len(op), (len(rendered), len(op))
    assert all(a["stage"] in (0, 1, 2, 3, 4, 5) for a in acts)
    dest = os.environ.get("BL_ACTIONS_MAP_OUT") or os.path.join(DATA, "actions-map.html")   # tests write a scratch copy
    tmp = f"{dest}.{os.getpid()}.tmp"   # the page loop and the sync round may write at the same moment
    with open(tmp, "w", encoding="utf-8") as f: f.write(page)
    os.replace(tmp, dest)
    per = ", ".join(f'{x["label"].replace("Build ", "")}: {x["n"]}' for x in nodes)
    print(f"actions map written {NOW:%H:%M:%S}: {len(acts)} rows, {len(op)} open, {len(dn)} done, {len(D['unparsed'])} unparsed, {len(nowhy)} open without why; nodes {per}")

CSS = """body{font:15px/1.45 system-ui,-apple-system,Segoe UI,Roboto,sans-serif;color:#1d2530;background:#fff;margin:0;overflow-x:hidden}
main{max-width:1880px;margin:0 auto;padding:10px 16px 40px}h1{font-size:22px;margin:6px 0}h2{font-size:17px;margin:22px 0 6px;padding-bottom:4px;border-bottom:1px solid #d5d9e0}
h3{font-size:15px;margin:16px 0 4px}h4{font-size:14px;margin:10px 0 2px}.muted{color:#5b6573;font-size:13px}.bad{color:#a4281c;font-weight:600}.warn{color:#a15c00;font-size:12px}
p{margin:4px 0}a{color:#1f5fa8}code{background:#eef1f5;padding:0 3px;border-radius:3px;font-size:12.5px;word-break:break-all}
.hdr{display:flex;flex-wrap:wrap;gap:6px 22px;align-items:baseline}.hdr .counts b{font-size:16px}
.legend{display:flex;flex-wrap:wrap;gap:4px 14px;font-size:12.5px;color:#5b6573;margin:4px 0 8px}.legend i{display:inline-block;width:12px;height:8px;border-radius:2px;margin-right:4px;vertical-align:middle}
.band{position:relative;display:grid;grid-template-columns:46% 1fr 22%;height:calc(100vh - 150px);min-height:480px;border:1px solid #d5d9e0;border-radius:6px;background:#fbfbfc}
.left{overflow-y:auto;overflow-x:hidden;padding:4px 8px 30px;border-right:1px solid #e3e6eb;background:#fff;position:relative;z-index:2}
.right{overflow-y:auto;padding:8px;display:flex;flex-direction:column;gap:5px;z-index:2;border-left:1px solid #e3e6eb;background:#fff}
svg.links{position:absolute;inset:0;width:100%;height:100%;pointer-events:none;z-index:1}
svg.links path{fill:none;stroke-width:1.6;opacity:.55;transition:opacity .12s}svg.links path.part{stroke-dasharray:4 3;opacity:.35}
.band.hov svg.links path{opacity:.06}.band.hov svg.links path.hl{opacity:1;stroke-width:2.6}
.gh{position:sticky;top:-4px;background:#eef1f5;font-weight:600;font-size:13px;padding:3px 8px;margin:8px -8px 2px;border-bottom:1px solid #d5d9e0;z-index:3}
.arow{padding:5px 6px;border-bottom:1px solid #eef1f5;cursor:pointer;border-radius:4px}.arow:hover,.arow:focus,.arow.hl{background:#eef4fb;outline:none}
.arow:focus-visible{outline:2px solid #1f5fa8}.l1{white-space:nowrap;overflow:hidden;text-overflow:ellipsis}.aid{display:inline-block;min-width:42px}
.l2{display:flex;align-items:center;gap:10px;font-size:12.5px}.who{color:#5b6573;width:150px;flex:none;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}.l3{font-size:12px;margin:2px 0 0 0}.dep{display:inline-block;padding:0 5px;margin-right:4px;border:1px solid #b9c2cf;border-radius:3px;color:#26313f;text-decoration:none;font-weight:600}.dep.live{border-color:#0a7d3b;color:#0a7d3b;animation:blink 1.4s ease-in-out infinite}.fndd{display:inline}.fndd[open]{display:block}.fndd summary{cursor:pointer;list-style:none}.rea{margin:8px 0 4px}.rea .rw{width:100%;box-sizing:border-box;font:inherit;font-size:12.5px}.rea .rbtn{margin-top:4px}.dep.fnd{border-color:#4a2a7a;color:#4a2a7a;font-weight:500}.fnd-badge{background:#4a2a7a;color:#fff;font-size:10px;font-weight:700;padding:1px 5px;border-radius:3px;margin-right:4px}.who.live{color:#0a7d3b;font-weight:600;animation:blink 1.4s ease-in-out infinite}
.segs i.live{background:#2f6fd6!important;animation:blink 1s steps(2,start) infinite}@keyframes blink{to{visibility:hidden}}.agent{font-size:11.5px;font-weight:600;color:#2f6fd6;margin-right:4px}.jsize{font-size:10.5px;font-weight:700;border-radius:3px;padding:0 4px;margin-right:4px;color:#fff;background:#888}.jsize.sS{background:#3a9a5b}.jsize.sM{background:#c58a12}.jsize.sL{background:#b23b3b}.spill{font-size:11px;font-weight:700;border-radius:9px;padding:1px 8px;color:#fff;vertical-align:1px}.spill.sS{background:#3a9a5b}.spill.sM{background:#c58a12}.spill.sL{background:#b23b3b}.nowl{flex-basis:100%;font-size:12px;color:#444;white-space:normal}.bar{display:flex;align-items:center;gap:6px;flex-wrap:wrap}.segs{display:inline-flex;gap:2px}.segs i{display:block;width:26px;height:8px;background:#e3e6eb;border-radius:2px}
.bar.small .segs i{width:18px;height:7px}.bw{font-weight:600;font-size:12.5px}.tick{font-size:11px;border:1px solid #1b6b3a;color:#1b6b3a;border-radius:8px;padding:0 6px}
.node{border:1px solid #d5d9e0;border-radius:6px;padding:4px 10px;background:#fbfbfc;cursor:pointer;display:flex;align-items:baseline;gap:8px;flex-wrap:wrap;font-size:14px}
.node:hover,.node.hl{border-color:#1f5fa8;background:#eef4fb}.node.sel{border:2px solid #1f5fa8;background:#e3eefa}.node.pub{border-color:#1b6b3a}
.node .st{font-size:12px;color:#5b6573}.node .st-published{color:#1b6b3a;font-weight:600}.node .st-being-cut,.node .st-cut-finished,.node .st-line-ready{color:#0e7c86;font-weight:600}.node .st-cut-failed{color:#a4281c;font-weight:600}
.node .tl{flex-basis:100%;font-size:11.5px;color:#5b6573;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;margin-top:-2px}.eta{font-size:11.5px;color:#5b6573;white-space:nowrap}.node .cnt{font-size:12.5px;margin-left:auto}
.was{font-size:11px;color:#a15c00;border:1px dashed #d9a35b;border-radius:8px;padding:0 6px;white-space:nowrap}
.filt{font-size:13px;margin:4px 0;min-height:18px}
table{border-collapse:collapse;width:100%;font-size:14px}th,td{text-align:left;padding:4px 8px;border-bottom:1px solid #e3e6eb;vertical-align:top}th{background:#eef1f5}
tr.hg th{background:#e7f0e9}tr.arow-h{cursor:pointer}tr.arow-h:hover,tr.arow-h:focus{background:#eef4fb;outline:none}
details{margin:6px 0}summary{cursor:pointer;font-weight:600}input.fb{font:inherit;padding:3px 6px;border:1px solid #c5cad3;border-radius:4px;width:280px}
button{font:inherit;padding:2px 10px;border:1px solid #c5cad3;border-radius:4px;background:#fff;cursor:pointer}
#panel{position:fixed;top:0;right:0;height:100vh;width:min(620px,92vw);background:#fff;border-left:1px solid #c5cad3;box-shadow:-6px 0 18px rgba(0,0,0,.12);z-index:20;overflow-y:auto;padding:14px 20px 40px;box-sizing:border-box;display:none}
#panel.open{display:block}#panel .x{position:absolute;top:8px;right:10px;font-size:20px;line-height:1;border:none;background:none}
#panel h2{margin-top:6px;padding-right:30px}dl.meta{display:grid;grid-template-columns:130px 1fr;gap:2px 10px;font-size:13.5px;margin:6px 0}dl.meta dt{color:#5b6573}dl.meta dd{margin:0}
.ask{background:#f6f7f9;border-left:3px solid #1f5fa8;padding:6px 10px}ul.ent{padding-left:18px}ul.ent li{margin:4px 0}#panel ul{padding-left:18px;font-size:14px}
ol.ssteps{margin:6px 0 10px;padding:6px 10px 6px 26px;background:#f6f7f9;border:1px solid #e3e6eb;border-radius:5px;font-size:13px}
ol.ssteps li{margin:2px 0;overflow-wrap:anywhere}ol.ssteps li.st-pending{color:#5b6573}ol.ssteps li.st-active{color:#1f5fa8}ol.ssteps li.st-reached b{color:#1d2530}
ul.work-log{list-style:none;padding-left:0!important;margin:6px 0}ul.work-log li.wi{border-left:3px solid #d5d9e0;padding:4px 0 4px 10px;margin:7px 0;overflow-wrap:anywhere}
.wh{font-size:13.5px}.wtime{color:#5b6573;font-size:12.5px}.wm{display:flex;flex-wrap:wrap;gap:4px 6px;align-items:center;margin:2px 0}.wres{font-size:13.5px;margin-top:2px}
.wout{display:inline-block;font-size:11.5px;font-weight:600;border-radius:9px;padding:0 7px;border:1px solid #c5cad3;color:#5b6573}
.wout.w-ok{border-color:#1b6b3a;color:#1b6b3a;background:#eef7f1}.wout.w-live{border-color:#1f5fa8;color:#1f5fa8;background:#eef4fb}
.wout.w-warn{border-color:#a15c00;color:#a15c00;background:#fdf6ec}.wout.w-bad{border-color:#a4281c;color:#a4281c;background:#fdf1ef}
.qgrid{display:grid;grid-template-columns:repeat(auto-fill,minmax(380px,1fr));gap:8px;margin:6px 0 4px}
.qcard{border:1px solid #d5d9e0;border-radius:6px;padding:8px 12px;background:#fbfbfc;min-width:0}.qq{font-size:15px;margin:0 0 6px;overflow-wrap:anywhere}
.chips{display:flex;flex-wrap:wrap;gap:4px 6px;margin:0 0 6px}.chip{font-size:13px;border:1px solid #c5cad3;border-radius:4px;padding:1px 8px;background:#fff;overflow-wrap:anywhere}
.chip.def{border-color:#1f5fa8}button.qopt{text-align:left;cursor:pointer}button.qopt[aria-pressed=true]{background:#1f5fa8;border-color:#1f5fa8;color:#fff}button.qopt[aria-pressed=true] .cl{color:#dde7f3}
.qans{margin:4px 0 6px}.qwl{display:block;font-size:12.5px;color:#5b6573}.qw{display:block;width:100%;box-sizing:border-box;font:inherit;font-size:13.5px;margin:2px 0 4px;padding:3px 6px;border:1px solid #c5cad3;border-radius:4px}
.qres{font-size:13px;margin:4px 0 0}.qres.ok{color:#1d6b35}.qres.bad{color:#a32020}pre.qcopy{white-space:pre-wrap;user-select:all;font-size:12.5px;background:#eef1f5;padding:4px 6px;border-radius:4px;margin:4px 0}.chip .cl{font-size:11px;color:#5b6573}.qs{font-size:12.5px;color:#5b6573;margin:1px 0;overflow-wrap:anywhere}
pre.qraw{white-space:pre-wrap;font-size:12.5px;background:#eef1f5;padding:6px 8px;border-radius:4px;margin:4px 0}
@media(max-width:1100px){.band{grid-template-columns:52% 1fr 26%}.who{width:110px}}"""

JS = r"""
const band=document.querySelector('.band'),left=band.querySelector('.left'),right=band.querySelector('.right'),svg=band.querySelector('svg.links');
const ALLN=[...band.querySelectorAll('.node')],ALLR=[...left.querySelectorAll('.arow')];let MODE='open';
function curL(){return left.querySelector('.lm[data-mode="'+MODE+'"]')||left}
function rows(){return [...curL().querySelectorAll('.arow')]}
function nodes(){return [...(right.querySelector('.rm[data-mode="'+MODE+'"]')||right).querySelectorAll('.node')]}
let filter=null,ftxt='',fchip=null,raf=0;
function nodeOf(k){return nodes().find(n=>n.dataset.key===k)}
// shared by the Actions filter (both modes) and the History search: one rule for what a word finds
function words(v){return v.trim().toLowerCase().split(/\s+/).filter(Boolean)}
function match(r,w){if(!w.length)return true;const q=r.dataset.q||'';
 if(w.length===1&&/^[a-z]\d+$/.test(w[0]))return new RegExp('(^|[^a-z0-9])'+w[0]+'(?![0-9])').test(q);return w.every(x=>q.includes(x))}
function hideEmptyGroups(c,hs){c.querySelectorAll(hs).forEach(g=>{let e=g.nextElementSibling,any=false;while(e&&!e.matches(hs)){if(!e.hidden)any=true;e=e.nextElementSibling}g.hidden=!any})}
// one visibility rule: the build card clicked, the chip pressed and the text typed all have to match
function has(r,k){return ((r.dataset.targets||'')+' '+(r.dataset.part||'')).split(' ').includes(k)}
const CH={waiting:r=>has(r,'waiting'),building:r=>r.dataset.stage==='3',none:r=>has(r,'none'),pending:r=>r.dataset.pend==='1',partly:r=>r.dataset.partly==='1'};
const af=document.getElementById('af'),chips=[...document.querySelectorAll('.fchip')];
function applyF(){let n=0;const R=rows(),w=words(ftxt);R.forEach(r=>{r.hidden=(!!filter&&!has(r,filter))||(!!fchip&&!CH[fchip](r))||!match(r,w);if(!r.hidden)n++});
 hideEmptyGroups(curL(),'.gh');
 const t=[];if(filter){const nn=nodeOf(filter);nn&&t.push(nn.querySelector('b').textContent)}if(fchip)t.push(chips.find(c=>c.dataset.chip===fchip).dataset.label);if(ftxt)t.push('"'+ftxt+'"');
 document.getElementById('filt').textContent=t.length?`Showing ${n} of ${R.length}${MODE==='done'?' completed':''}: ${t.join(' + ')}`+(n?' (click or clear it to show all)':' (nothing matches)'):'';left.scrollTop=0;req()}
chips.forEach(c=>{c.dataset.label=c.textContent;const L=left.querySelector('.lm[data-mode="'+(c.dataset.m||'open')+'"]')||left;c.textContent+=' ('+[...L.querySelectorAll('.arow')].filter(CH[c.dataset.chip]).length+')';
 c.addEventListener('click',()=>{fchip=fchip===c.dataset.chip?null:c.dataset.chip;chips.forEach(x=>x.setAttribute('aria-pressed',x.dataset.chip===fchip?'true':'false'));applyF()})});
af.addEventListener('input',()=>{ftxt=af.value.trim().toLowerCase();applyF()});
// Open | Completed switch: replaces the list; the typed text carries over, the chip and the clicked card are cleared
const MB=[...document.querySelectorAll('.fmode')];
function setMode(m,push){MODE=m;left.querySelectorAll('.lm').forEach(x=>x.hidden=x.dataset.mode!==m);right.querySelectorAll('.rm').forEach(x=>x.hidden=x.dataset.mode!==m);
 MB.forEach(b=>b.setAttribute('aria-pressed',b.dataset.mode===m?'true':'false'));chips.forEach(c=>{c.hidden=(c.dataset.m||'open')!==m});fchip=null;filter=null;
 chips.forEach(x=>x.setAttribute('aria-pressed','false'));ALLN.forEach(x=>x.classList.remove('sel'));
 if(push!==false)(function(u){try{history.replaceState(null,'',u)}catch(e){}})(m==='done'?'#actions/completed':'#actions');applyF()}
MB.forEach(b=>b.addEventListener('click',()=>setMode(b.dataset.mode)));
const BALL=document.getElementById('ball');if(BALL)BALL.addEventListener('click',()=>{right.querySelectorAll('.node.more').forEach(x=>x.hidden=false);BALL.remove();req()});
function draw(){raf=0;const b=band.getBoundingClientRect(),lb=left.getBoundingClientRect();let out='';
 svg.setAttribute('viewBox',`0 0 ${b.width} ${b.height}`);
 for(const r of rows()){if(r.hidden)continue;const rb=r.getBoundingClientRect();const y=rb.top+rb.height/2;
  if(y<lb.top+14||y>lb.bottom-4)continue;const x1=lb.right-b.left,y1=y-b.top;
  const t=(r.dataset.targets||'').split(' ').filter(Boolean).map(k=>[k,'']).concat((r.dataset.part||'').split(' ').filter(Boolean).map(k=>[k,'part']));
  for(const [k,cls] of t){const n=nodeOf(k);if(!n)continue;const nb=n.getBoundingClientRect();
   const x2=nb.left-b.left,y2=Math.max(4,Math.min(b.height-4,nb.top+nb.height/2-b.top)),dx=(x2-x1)*.5;
   out+=`<path class="${cls}" data-id="${r.dataset.id}" data-k="${k}" stroke="${r.dataset.col}" d="M${x1},${y1} C${x1+dx},${y1} ${x2-dx},${y2} ${x2},${y2}"/>`}}
 svg.innerHTML=out;applyHl()}
function req(){if(!raf)raf=requestAnimationFrame(draw)}
let hl=null;function applyHl(){band.classList.toggle('hov',!!hl);rows().forEach(r=>r.classList.remove('hl'));nodes().forEach(n=>n.classList.remove('hl'));
 if(!hl)return;svg.querySelectorAll('path').forEach(p=>p.classList.toggle('hl',hl.id?p.dataset.id===hl.id:p.dataset.k===hl.k));
 if(hl.id){const r=rows().find(r=>r.dataset.id===hl.id);r&&r.classList.add('hl');svg.querySelectorAll('path.hl').forEach(p=>{const n=nodeOf(p.dataset.k);n&&n.classList.add('hl')})}
 else{const n=nodeOf(hl.k);n&&n.classList.add('hl');rows().forEach(r=>{if(((r.dataset.targets||'')+' '+(r.dataset.part||'')).split(' ').includes(hl.k))r.classList.add('hl')})}}
ALLR.forEach(r=>{r.addEventListener('mouseenter',()=>{hl={id:r.dataset.id};applyHl()});r.addEventListener('mouseleave',()=>{hl=null;applyHl()})});
ALLN.forEach(n=>{n.addEventListener('mouseenter',()=>{hl={k:n.dataset.key};applyHl()});n.addEventListener('mouseleave',()=>{hl=null;applyHl()});
 const act=()=>{const gh=curL().querySelector('.gh[data-group="'+n.dataset.key+'"]');if(gh){if(filter){filter=null;applyF()}nodes().forEach(x=>x.classList.toggle('sel',x===n));left.scrollTo({top:left.scrollTop+gh.getBoundingClientRect().top-left.getBoundingClientRect().top,behavior:'smooth'});return}filter=filter===n.dataset.key?null:n.dataset.key;nodes().forEach(x=>x.classList.toggle('sel',x.dataset.key===filter));
  applyF()};
 n.addEventListener('click',act);n.addEventListener('keydown',e=>{if(e.key==='Enter'||e.key===' '){e.preventDefault();act()}})});
left.addEventListener('scroll',req,{passive:true});band.querySelector('.right').addEventListener('scroll',req,{passive:true});
window.addEventListener('resize',req);window.addEventListener('scroll',req,{passive:true});
// detail panel
const panel=document.getElementById('panel'),body=document.getElementById('pbody');let lastFocus=null,downInPanel=false;
function openD(id,push){const t=document.getElementById('d-'+id);if(!t)return;lastFocus=document.activeElement;body.innerHTML='';body.appendChild(t.content.cloneNode(true));
 panel.classList.add('open');panel.scrollTop=0;panel.querySelector('.x').focus();if(push!==false&&location.hash!=='#'+id)(function(u){try{history.replaceState(null,'',u)}catch(e){}})('#'+id)}
function closeD(){panel.classList.remove('open');(function(u){try{history.replaceState(null,'',u)}catch(e){}})('#'+((window.blTab||'actions')==='actions'&&MODE==='done'?'actions/completed':(window.blTab||'actions')));lastFocus&&lastFocus.focus&&lastFocus.focus()}
document.addEventListener('mousedown',e=>{downInPanel=panel.contains(e.target)});
document.addEventListener('click',e=>{const startedIn=downInPanel;downInPanel=false;
 const r=e.target.closest('.arow,.arow-h');if(r){openD(r.dataset.id);return}
 const a=e.target.closest('a.jl');if(a){e.preventDefault();openD(a.getAttribute('href').slice(1));return}
 if(e.target.closest('a[href^="#A"],a[href^="#D"]'))return;
 if(!panel.classList.contains('open'))return;
 if(startedIn||panel.contains(e.target))return;
 const sel=window.getSelection&&window.getSelection();
 if(sel&&!sel.isCollapsed&&sel.anchorNode&&panel.contains(sel.anchorNode))return;
 closeD()});
document.addEventListener('keydown',e=>{if(e.key==='Escape'&&panel.classList.contains('open')){closeD();return}
 const r=e.target.closest&&e.target.closest('.arow,.arow-h');if(r&&e.key==='Enter'){e.preventDefault();openD(r.dataset.id)}});
panel.querySelector('.x').addEventListener('click',closeD);
// job filter and show all
const jt=[...document.querySelectorAll('tr.jr')],jf=document.getElementById('jf'),jb=document.getElementById('jall');let jallOn=false;
function jshow(){const q=jf.value.trim().toLowerCase();let n=0,m=0;jt.forEach(r=>{const ok=!q||r.textContent.toLowerCase().includes(q);if(ok)m++;r.hidden=!ok||(!jallOn&&!q&&++n>25)});
 jb.hidden=jt.length<=25||!!q;jb.textContent=jallOn?'Show the first 25':`Show all ${jt.length}`;document.getElementById('jn').textContent=q?`${m} match`:''}
jf.addEventListener('input',jshow);jb.addEventListener('click',()=>{jallOn=!jallOn;jshow()});jshow();
const hrows=[...document.querySelectorAll('#hist tr.arow-h')],hb=document.getElementById('hall'),hf=document.getElementById('hf'),hres=document.getElementById('hres');let hallOn=false;
const hx=[...document.querySelectorAll('#tab-history .hx tr[data-q]')];
function hshow(){const w=words(hf?hf.value:'');let n=0,m=0;hrows.forEach(r=>{if(w.length){r.hidden=!match(r,w);if(!r.hidden)m++}else r.hidden=!hallOn&&++n>25});
 hideEmptyGroups(document.getElementById('hist'),'tr.hg');let x=0;hx.forEach(r=>{r.hidden=!!w.length&&!match(r,w);if(w.length&&!r.hidden)x++});
 document.querySelectorAll('#tab-history details').forEach(d=>{if(w.length)d.open=!!d.querySelector('tr[data-q]:not([hidden])')});
 hb.hidden=hrows.length<=25||!!w.length;hb.textContent=hallOn?'Show the first 25':`Show all ${hrows.length}`;
 if(!hres)return;const q=hf.value.trim();if(!w.length){hres.textContent='';return}
 if(m||x){hres.textContent=`${m} of ${hrows.length} finished actions match "${q}"`+(x?`; ${x} more in the answered questions, D rows and dropped rows`:'');return}
 hres.textContent=`Nothing matches "${q}". It may still be open: `;const a=document.createElement('a');a.href='#actions';a.textContent='search open actions';
 a.addEventListener('click',e=>{e.preventDefault();go('actions');setMode('open');af.value=hf.value;af.dispatchEvent(new Event('input'))});hres.appendChild(a)}
hb.addEventListener('click',()=>{hallOn=!hallOn;hshow()});if(hf)hf.addEventListener('input',hshow);hshow();
draw();
// search box over the agents working now (owner 9 Dec)
(function(){const f=document.getElementById('rf');if(!f)return;const rows=[...document.querySelectorAll('#runtab tr[data-fam]')],n=document.getElementById('rn'),
 bs=[...document.querySelectorAll('.lg .lb')],none=document.getElementById('rnone'),K='bl-runfilter';
 const fams=new Set();let od=false;
 try{const v=JSON.parse(sessionStorage.getItem(K)||'{}');(v.f||[]).forEach(x=>fams.add(x));od=!!v.od;if(v.q)f.value=v.q}catch(e){}
 const go=()=>{const q=f.value.trim().toLowerCase();let k=0;
  rows.forEach(r=>{const on=(!fams.size||fams.has(r.dataset.fam))&&(!od||!!r.dataset.state)&&(!q||r.textContent.toLowerCase().includes(q));r.style.display=on?'':'none';k+=on});
  document.querySelectorAll('#runtab tbody').forEach(t=>{t.style.display=[...t.querySelectorAll('tr[data-fam]')].some(r=>r.style.display!=='none')?'':'none'});
  bs.forEach(b=>{const x=b.dataset.f;b.setAttribute('aria-pressed',x==='all'?String(!fams.size&&!od):x==='od'?String(od):String(fams.has(x)))});
  const act=q||fams.size||od;n.innerHTML=act?'Showing '+k+' of '+rows.length+' <a href="#jobs" class="rclr">Clear</a>':'';if(none)none.hidden=!(act&&!k);
  try{sessionStorage.setItem(K,JSON.stringify({f:[...fams],od,q:f.value}))}catch(e){}};
 bs.forEach(b=>b.addEventListener('click',()=>{const x=b.dataset.f;if(x==='all'){fams.clear();od=false}else if(x==='od')od=!od;else fams.has(x)?fams.delete(x):fams.add(x);go()}));
 document.addEventListener('click',e=>{if(e.target.closest('.rclr')){e.preventDefault();fams.clear();od=false;f.value='';go()}});
 f.addEventListener('input',go);go()})();
// reassessment requests from the detail panel (owner 9 Dec): sent to the listener on this PC, done by reassess.py
document.addEventListener('click',async e=>{const b=e.target.closest('.rbtn');if(!b)return;const box=b.closest('.rea'),res=box.querySelector('.rres'),w=box.querySelector('.rw');
 const g=document.querySelector('[data-port]');const url=location.protocol.startsWith('http')?'':'http://127.0.0.1:'+(g?g.dataset.port:'');
 b.disabled=true;res.textContent='Sending...';
 try{const r=await fetch(url+'/reassess',{method:'POST',headers:{'Content-Type':'text/plain'},body:JSON.stringify({id:box.dataset.aid,words:w.value.trim()})});const j=await r.json().catch(()=>null);
  if(r.ok&&j&&j.ok){res.textContent='Asked at '+j.recorded.at.slice(-5)+'. The card updates within a few minutes (reload to see it).';w.disabled=true;return}
  res.textContent='Not sent: '+((j&&j.error)||('answer '+r.status))}catch(err){res.textContent='Not sent: the page could not reach the listener on this PC.'}
 b.disabled=false});
// answers from the page: option + own words, sent to the listener on this PC, else copied for the chat
(function(){const g=document.querySelector('.qgrid[data-port]');if(!g)return;const url=location.protocol.startsWith('http')?'':'http://127.0.0.1:'+g.dataset.port;
 function pad(n){return (n<10?'0':'')+n}function stamp(){const d=new Date();return d.getFullYear()+'-'+pad(d.getMonth()+1)+'-'+pad(d.getDate())+' '+pad(d.getHours())+':'+pad(d.getMinutes())}
 function say(c,cls,txt,copy){const r=c.querySelector('.qres');r.className='qres '+cls;r.textContent=txt;const old=c.querySelector('pre.qcopy');old&&old.remove();
  if(copy){const p=document.createElement('pre');p.className='qcopy';p.textContent=copy;r.after(p)}}
 async function copyText(t){try{await navigator.clipboard.writeText(t);return true}catch(e){}
  try{const a=document.createElement('textarea');a.value=t;document.body.appendChild(a);a.select();const ok=document.execCommand('copy');a.remove();return ok}catch(e){return false}}
 document.querySelectorAll('.qcard[data-qid]').forEach(c=>{const opts=[...c.querySelectorAll('button.qopt')],send=c.querySelector('.qsend'),w=c.querySelector('.qw');if(!send)return;
  opts.forEach(b=>b.addEventListener('click',()=>{const on=b.getAttribute('aria-pressed')!=='true';opts.forEach(x=>x.setAttribute('aria-pressed','false'));if(on)b.setAttribute('aria-pressed','true');
   say(c,'',on?'Option '+b.dataset.n+' chosen, not sent yet. Press Send answer.':'')}));
  send.addEventListener('click',async()=>{const b=opts.find(x=>x.getAttribute('aria-pressed')==='true'),words=w.value.trim(),id=c.dataset.qid;
   if(!b&&!words){say(c,'bad','Choose an option or write your answer first.');return}
   const what=(b?'option '+b.dataset.n+', '+b.dataset.t:'no option')+(words?'; my words: '+words:'');
   send.disabled=true;say(c,'','Sending...');let res=null,err='';
   try{const ac=new AbortController();const t=setTimeout(()=>ac.abort(),4000);
    const r=await fetch(url+'/answer',{method:'POST',headers:{'Content-Type':'text/plain'},body:JSON.stringify({id:id,option:b?+b.dataset.n:null,words:words}),signal:ac.signal});
    clearTimeout(t);res=await r.json().catch(()=>null);if(!r.ok||!res||!res.ok){err=(res&&res.error)||('the listener answered '+r.status);res=null}}catch(e){err='the page could not reach the answer listener on this PC'}
   if(res){opts.forEach(x=>x.disabled=true);w.disabled=true;
    say(c,'ok','Recorded '+res.recorded.at+': '+id+', '+what+'. It leaves the open list now; the register takes it within 3 minutes.');c.classList.add('qdone');setTimeout(()=>{c.style.display='none'},2500);return}
   send.disabled=false;const line=id+': '+what;
   if(/not an open question/.test(err)){say(c,'bad','Not sent: '+err+' (already answered or removed). Reload the page.');return}
   const copied=await copyText(line);
   say(c,'bad','Not sent: '+err+'. '+(copied?'The answer was copied; paste it in the chat:':'Copy this line and paste it in the chat:'),line)})})})();
"""

if __name__ == "__main__":
    render(load_all())
