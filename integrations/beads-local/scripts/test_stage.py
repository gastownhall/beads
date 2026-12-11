#!/usr/bin/env python
"""test_stage.py: self-test of the stage rule (stagerule.py) on made-up inputs; plain asserts, no tracker calls, no
settings needed (it pins its own: a temporary BL_HOME/BL_DATA, prefix A, branch prefix job).
Run: python scripts/test_stage.py"""
import os, sys, tempfile
from datetime import datetime, timezone, timedelta
_tmp = tempfile.mkdtemp(prefix="bl-test-stage-")
os.environ.update(BL_CONFIG=os.path.join(_tmp, "no-config"), BL_HOME=_tmp, BL_OUT=_tmp, BL_DATA=os.path.join(_tmp, "data"),
                  BL_ACTION_PREFIX="A", BL_BRANCH_PREFIX="job", BL_CLAIM_GRACE_H="6")
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import stagerule as R

NOW = datetime(2026, 12, 7, 15, 0, tzinfo=timezone.utc)
def iso(dt): return dt.strftime("%Y-%m-%dT%H:%M:%SZ")
briefs = {"/b/j5.md": {"A1", "A2", "A3", "A4", "A5"}, "/b/old.md": {"A6"}}
jobs_tsv = "\n".join([
    "2026-12-07 19:27\tpc2\tpc2\tjobL5\tA1\tC:/w/r\t/b/j5.md\trunning",          # covers five actions
    "2026-12-07 10:00\tpc2\tpc2\tjobL1\tA6\tC:/w/r\t/b/old.md\tended",            # ended
    "2026-12-07 19:27\tserver\tastra\ta7-x\tA7\tabc\t/b/none.md\trunning",       # server name differs in running.tsv
    "2026-12-07 09:00\tpc2\tpc2\tjobL0\tA12\tC:/w/r\t/b/none.md\trunning",       # jobs.tsv says running, running.tsv does not
])
running_tsv = "time,machine,job,started,action\n2026-12-07 19:31,pc2,jobL5,2026-12-07 19:27,A1\n2026-12-07 19:31,server,astra-a7-x,2026-12-07 19:27,\n"
jobs = R.jobs_from(jobs_tsv, running_tsv, brief=lambda p: briefs.get(p, set()))
land = R.land_lines("# ORDER (owner, A9): notes, not a branch\njob/fix-a8 1234abc (pc2 L9) A8: built\njob/a2-x 9999fff A2: built too\n")
sched = [dict(u="U1", ruling="ruled 6 Dec", actions=["A10"], build=None)]
def act(n, status="In progress", notes=""): return dict(id=f"A{n}", status=status, notes=notes, request="r")
def iss(n, status="open", assignee=None, labels=None, upd=NOW - timedelta(days=2), created="2026-12-06T00:00:00Z"):
    return dict(id=f"t-{n}", title=f"A{n}: t", status=status, assignee=assignee, labels=[f"A{n}"] + (labels or []), updated_at=iso(upd), created_at=created)
def st(a, i): return R.stage_of(a, i, jobs, land, sched, NOW)

# jobs: names, liveness
byname = {j["name"]: j for j in jobs}
assert byname["jobL5"]["running"] and byname["a7-x"]["running"] and byname["a7-x"]["live_name"] == "astra-a7-x"
assert not byname["jobL1"]["running"] and not byname["jobL0"]["running"], "only running.tsv says what runs now"
assert byname["jobL5"]["actions"] == {"A1", "A2", "A3", "A4", "A5"}

# a job covering five actions: every one is building, held by the job
for n in (1, 3, 4, 5):
    s = st(act(n), iss(n))
    assert s["label"] == "stage-building" and s["holder"] == "jobL5", (n, s)
# ... unless a land-queue line names it: built (label), still held (status in_progress)
s = st(act(2), iss(2)); assert s["label"] == "stage-built" and s["holder"] == "jobL5", s
assert R.comment_for(s) == "stage: built, job/a2-x @ 9999fff in the land queue; jobL5 on pc2 since 19:27 still running", R.comment_for(s)
# a job that ended, nothing in the land queue: worked-on, nobody holds it, its stale claim goes back to open
s = st(act(6), iss(6, "in_progress", "jobL1", upd=NOW - timedelta(minutes=5)))
assert s["label"] == "stage-worked-on" and s["holder"] == "", s
assert R.comment_for(s) == "stage: worked-on, last job jobL1 on pc2 ended; nothing in the land queue"
# server job: running.tsv name astra-a7-x
s = st(act(7), iss(7)); assert s["label"] == "stage-building" and s["holder"] == "astra-a7-x", s
# a land-queue line: built; a '#' note line naming an action does not count
s = st(act(8), iss(8)); assert s["label"] == "stage-built" and s["holder"] == "", s
assert R.comment_for(s) == "stage: built, job/fix-a8 @ 1234abc in the land queue"
assert st(act(9), iss(9))["label"] == "stage-asked"
# designed: a schedule ruling or the register notes
assert st(act(10), iss(10))["label"] == "stage-designed"
assert st(act(11, notes="design note in docs/x.md"), iss(11))["label"] == "stage-designed"
# jobs.tsv 'running' without running.tsv: ended
assert st(act(12), iss(12))["label"] == "stage-worked-on"
# a session's hand claim (not a job name): held for GRACE hours after its last update, then not
s = st(act(13), iss(13, "in_progress", "lead-session", upd=NOW - timedelta(hours=1))); assert s["holder"] == "lead-session" and s["label"] == "stage-building"
s = st(act(13), iss(13, "in_progress", "lead-session", upd=NOW - timedelta(hours=7))); assert s["holder"] == "" and s["label"] == "stage-asked"
# two live jobs on one action: the current holder is kept (no flapping)
jobs2 = R.jobs_from(jobs_tsv + "\n2026-12-07 19:30\tpc2\tpc2\tjobL6\tA1\tC:/w/r\t/b/none.md\trunning",
                    running_tsv + "2026-12-07 19:31,pc2,jobL6,2026-12-07 19:30,A1\n", brief=lambda p: briefs.get(p, set()))
assert R.stage_of(act(1), iss(1, "in_progress", "jobL5"), jobs2, land, sched, NOW)["holder"] == "jobL5"
assert R.stage_of(act(1), iss(1), jobs2, land, sched, NOW)["holder"] == "jobL6"   # nobody held it: the newest job

# plan: writes only what changed; done rows untouched; one comment per real transition
acts = [act(1), act(6), act(8), act(9), act(14, status="Done in build 150")]
issues = [iss(1), iss(6, "in_progress", "jobL1"), iss(8, labels=["stage-built"]), iss(9), iss(14, "in_progress", "jobL1"),
          dict(id="t-x", title="no action number", status="in_progress", assignee="jobL1", labels=[], updated_at=iso(NOW), created_at="2026-12-01T00:00:00Z"),
          iss(9, created="2026-12-07T00:00:00Z") | dict(id="t-9b")]   # a later finding under A9: not the own issue
P = {c["action"]: c for c in R.plan(acts, issues, jobs, land, sched, NOW)}
assert set(P) == {"A1", "A6", "A9", "A14"}, P.keys()                # A8 already right, no-number issue untouched
# a Done action: its issue is closed with one comment and loses its stage label; once closed and bare, nothing is written
assert P["A14"]["status"] == "closed" and P["A14"]["comment"].startswith("stage: closed") and P["A14"]["add"] is False
assert R.plan([act(14, status="Done in build 150")], [iss(14, "open", labels=["stage-built"])], jobs, land, sched, NOW)[0]["old"] == ["stage-built"]
assert R.plan([act(14, status="Done in build 150")], [iss(14, "closed")], jobs, land, sched, NOW) == []
assert P["A1"]["status"] == "in_progress" and P["A1"]["assignee"] == "jobL5" and P["A1"]["label"] == "stage-building" and P["A1"]["comment"].startswith("stage: building, jobL5")
assert P["A6"]["status"] == "open" and P["A6"]["assignee"] == "" and P["A6"]["label"] == "stage-worked-on" and P["A6"]["comment"]
assert P["A9"]["id"] == "t-9" and P["A9"]["status"] is None and P["A9"]["comment"] is None   # first labelled asked: no comment
# idempotent: the issues as the plan leaves them plan nothing
after = []
for i in issues:
    c = next((c for c in P.values() if c["id"] == i["id"]), None)
    if c:
        i = dict(i, labels=[l for l in i["labels"] if l not in c["old"]] + ([c["label"]] if c["label"] not in i["labels"] else []))
        if c["status"]: i["status"] = c["status"]
        if c["assignee"] is not None: i["assignee"] = c["assignee"] or None
    after.append(i)
assert R.plan(acts, after, jobs, land, sched, NOW) == [], R.plan(acts, after, jobs, land, sched, NOW)
# a transition later removes the old label and comments
moved = [dict(i, labels=["A9", "stage-asked"]) if i["id"] == "t-9" else i for i in after]
land2 = land + R.land_lines("job/a9-y 5555aaa A9: built")
# slash-joined lists name every action; ids inside a branch path do not
_sl = R.land_lines("A62/A3/A121/A123 | claude/opus-a62-undo-finish 853671928 | built" + chr(10) + "claude/code-atlas f0f27bb86 A141/A142 code atlas" + chr(10) + "claude/a7/a8-x 1234567 built")
assert _sl[0]["actions"] == {"A62", "A3", "A121", "A123"}, _sl[0]
assert _sl[1]["actions"] == {"A141", "A142"}, _sl[1]
assert _sl[2]["actions"] == set(), _sl[2]
c = R.plan(acts, moved, jobs, land2, sched, NOW)[0]
assert c["action"] == "A9" and c["old"] == ["stage-asked"] and c["label"] == "stage-built" and c["comment"] == "stage: built, job/a9-y @ 5555aaa in the land queue"
# blocked issues keep their status
c = R.plan([act(3)], [iss(3, "blocked")], jobs, land, sched, NOW)[0]
assert c["status"] == "in_progress"   # a live job on it: in progress (as settle.py did)
assert R.plan([act(9)], [iss(9, "blocked")], jobs, land, sched, NOW)[0]["status"] is None
# the register parser and the action prefix
reg = ("# r\n\n## Open\n\n| No | Asked | Request | Status | Who | When | Notes |\n|---|---|---|---|---|---|---|\n"
       "| A1 | 1 Dec | x | In progress | - | build 104 | ruled |\n| D1 | 1 Dec | y | build 100 | proof |\n| A2 | 1 Dec | z | Dropped |\n")
p = os.path.join(_tmp, "reg.md"); open(p, "w", encoding="utf-8").write(reg)
_, A, D, Dr, U = R.parse_register(p)
assert [a["id"] for a in A] == ["A1"] and [d["id"] for d in D] == ["D1"] and [d["id"] for d in Dr] == ["A2"] and not U, (A, D, Dr, U)
# multi-action jobs.tsv column (slash-separated), moved brief resolution, and FAILED-TO-START exclusion
qdir = os.path.join(_tmp, "queue"); sdir = os.path.join(qdir, "started"); os.makedirs(sdir, exist_ok=True)
open(os.path.join(sdir, "01-multi.md"), "w", encoding="utf-8").write("<!-- queue: builder=opus name=multi action=A20/A21 size=M -->\n# A20 / A21 / A22: multi\n")
open(os.path.join(sdir, "80-rv.md"), "w", encoding="utf-8").write("<!-- queue: layer=check builder=grok name=rv-x action=A30 size=S -->\n# Review of A20 (branch job/x at 1234567)\n")
assert R.brief_actions(os.path.join(qdir, "01-multi.md")) == {"A20", "A21", "A22"}, R.brief_actions(os.path.join(qdir, "01-multi.md"))
assert R.brief_actions(os.path.join(qdir, "80-rv.md")) == {"A30"}, R.brief_actions(os.path.join(qdir, "80-rv.md"))
mjobs = R.jobs_from(
    "2026-12-07 10:00\tserver\topus\tmulti\tA20/A21\tbase\t/none\tended\n"
    "2026-12-07 10:05\tserver\tgrok\tfail1\tA23\tbase\t/none\tFAILED-TO-START\n",
    "time,machine,job,started,action\n",
)
assert {j["name"]: j["actions"] for j in mjobs}["multi"] == {"A20", "A21"}
assert R.stage_of(act(21), iss(21), mjobs, [], [], NOW)["label"] == "stage-worked-on"
assert R.stage_of(act(23), iss(23), mjobs, [], [], NOW)["label"] == "stage-asked", "FAILED-TO-START must not count as worked-on"

# stage.py uses close --force for Done actions so stale blockers do not fail stage sync
import stage as ST
calls = ST.calls_for([dict(id="t-30", action="A30", label="stage-published", old=["stage-built"], add=False, status="closed", assignee=None, comment="stage: closed, Done")])
assert calls[0][0] == [["update", "t-30", "--remove-label", "stage-built"], ["close", "t-30", "--force", "--reason", "stage: closed, Done"]], calls

# planned build labels: set build-<N> / build-future, remove stale build-*, keep published build, batch pure adds
bp_file = os.path.join(_tmp, "build-plan.txt")
open(bp_file, "w", encoding="utf-8").write("\n".join([
    "# comment",
    "build 172 | next | A8 A9",
    "future | pool | A10",
    "tooling | infra | A11",
]) + "\n")
bplan = R.parse_plan(bp_file)
assert bplan == {"A8": "build-172", "A9": "build-172", "A10": "build-future"}, bplan
bp_acts = [act(8), act(9), act(10), act(11), act(14, status="Done in build 150")]
bp_issues = [
    iss(8, labels=["stage-built", "build-148"]),          # stale build-148 -> replace with build-172
    iss(9, labels=["stage-asked"]),                       # missing build-172 -> pure add (batched)
    iss(10, labels=["stage-designed", "build-future"]),   # already matches -> no change
    iss(11, labels=["stage-asked"]),                      # tooling -> no build label
    iss(14, "closed", labels=["build-150"]),              # published -> keeps build-150
]
bp_changes = R.plan(bp_acts, bp_issues, [], land, sched, NOW, build_plan=bplan)
bp_by_act = {c["action"]: c for c in bp_changes}
assert set(bp_by_act) == {"A8", "A9"}, bp_by_act
assert bp_by_act["A8"]["add_labels"] == ["build-172"] and bp_by_act["A8"]["old"] == ["build-148"] and bp_by_act["A8"]["comment"] is None
assert bp_by_act["A9"]["add_labels"] == ["build-172"] and bp_by_act["A9"]["old"] == [] and bp_by_act["A9"]["comment"] is None
# batching: pure single-label build additions batch together in calls_for
bp_calls = ST.calls_for([bp_by_act["A9"], dict(bp_by_act["A9"], id="t-99", action="A99")])
assert bp_calls == [([["update", "t-9", "t-99", "--add-label", "build-172"]], [bp_by_act["A9"], dict(bp_by_act["A9"], id="t-99", action="A99")])], bp_calls

print("test_stage: all checks passed")
