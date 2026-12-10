#!/usr/bin/env python3
"""test_audit_fixes.py: unit tests for build_times, dashboard, tabs, and eta fixes on made-up inputs."""
import importlib, os, sys, tempfile
from datetime import datetime

_tmp = tempfile.mkdtemp(prefix="bl-test-audit-")
_data = os.path.join(_tmp, "data")
_col = os.path.join(_data, "collected")
os.makedirs(_col, exist_ok=True)
os.makedirs(os.path.join(_data, "snapshot"), exist_ok=True)

today = datetime.now().strftime("%Y-%m-%d")
open(os.path.join(_data, "jobs.tsv"), "w", encoding="utf-8").write("\n".join([
    f"{today} 00:10\tthis-pc\tagy\tjob-one\tA1/A2\tbase\t/b/1.md\tended",
    f"{today} 00:15\tserver\topus\tjob-two\tA3\tbase\t/b/2.md\tended",
    f"{today} 00:20\tpc2\tpc2\tjobts-job-one\tA4\tC:/r\t/b/3.md\tended",
    f"{today} 00:25\tserver\tagys\tjob-three\tA5\tbase\t/b/4.md\tended",
]) + "\n")
open(os.path.join(_data, "running.tsv"), "w", encoding="utf-8").write("time,machine,job,started,action\n")
open(os.path.join(_data, "usage.csv"), "w", encoding="utf-8").write("time,machine,cpu_percent,mem_percent,jobs,cores\n")
open(os.path.join(_data, "snapshot", "issues.json"), "w", encoding="utf-8").write("[]")
open(os.path.join(_data, "snapshot", "ready.json"), "w", encoding="utf-8").write("[]")
open(os.path.join(_data, "sync-loop.log"), "w", encoding="utf-8").write(
    f"== 00:35:00\n"
    f"COLLECTED agy-job-one (exit 0): server/agy-job-one@1111aaaa (pushed to origin as job/agy-job-one) | ok | files in {_col}/agy-job-one\n"
    f"COLLECTED opus-job-two (exit 0): server/opus-job-two@2222bbbb (pushed to origin as job/opus-job-two) | ok | files in {_col}/opus-job-two\n"
)
open(os.path.join(_col, "index.tsv"), "w", encoding="utf-8").write(
    f"{today} 00:30\tjobts-job-one\texit 0\t\tno\n"
    f"{today} 00:40\tagys-job-three\texit 0\tserver/agys-job-three@3333cccc\tyes\n"
)
os.makedirs(os.path.join(_col, "agy-job-one"), exist_ok=True)
os.makedirs(os.path.join(_col, "opus-job-two"), exist_ok=True)
os.makedirs(os.path.join(_col, "jobts-job-one"), exist_ok=True)
os.makedirs(os.path.join(_col, "agys-job-three"), exist_ok=True)
open(os.path.join(_data, "job-size.tsv"), "w", encoding="utf-8").write("job-one\tS\tx\njob-two\tM\ty\njobts-job-one\tS\tz\njob-three\tS\tw\n")

os.environ.update(
    BL_CONFIG=os.path.join(_tmp, "no-config"),
    BL_HOME=_tmp,
    BL_OUT=_tmp,
    BL_DATA=_data,
    BL_ACTION_PREFIX="A",
    BL_BRANCH_PREFIX="job",
    BL_PC2_NAME="pc2",
    BL_YEAR=str(datetime.now().year),
)

root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(root, "scripts"))
sys.path.insert(0, os.path.join(root, "pages"))

import build_times, dashboard, tabs, eta

# 1. build_times.read_takeover parses ~HH:MM, HH:Mx, and **date:** PUBLISHED build N
tk = os.path.join(_tmp, "TAKEOVER.md")
open(tk, "w", encoding="utf-8").write("\n".join([
    "- PUBLISHED build 160 = d0f1fdeb2 (8 Dec ~14:50; ok)",
    "- PUBLISHED build 163 = 92f9ec9ad (8 Dec 23:5x; ok)",
    "- PUBLISHED build 168 = 8ba0998e0 (9 Dec ~15:25; ok)",
    "**10 Dec 00:45:** PUBLISHED build 169 (2fb10b95c): ok",
]))
builds = {}
build_times.read_takeover(tk, builds)
for b in (160, 163, 168, 169):
    assert b in builds and "publish" in builds[b]["_tk"], (b, builds.get(b))
assert builds[160]["_tk"]["publish"].strftime("%d %b %H:%M") == "08 Dec 14:50"
assert builds[163]["_tk"]["publish"].strftime("%d %b %H:%M") == "08 Dec 23:50"
assert builds[168]["_tk"]["publish"].strftime("%d %b %H:%M") == "09 Dec 15:25"
assert builds[169]["_tk"]["publish"].strftime("%d %b %H:%M") == "10 Dec 00:45"

# 2. dashboard.jobrow matches opus-, agy-, agys-, and bare names
assert dashboard.jobrow("agy-job-one")[4] == "A1/A2"
assert dashboard.jobrow("opus-job-two")[4] == "A3"
assert dashboard.jobrow("agys-job-three")[4] == "A5"
assert dashboard.jobrow("jobts-job-one")[4] == "A4"

# 3. tabs.job_machine preserves this-pc and pc2
assert tabs.job_machine(dashboard, "agy-job-one", "server/agy-job-one@1111aaaa") == "this-pc"
assert tabs.job_machine(dashboard, "opus-job-two", "server/opus-job-two@2222bbbb") == "server"
assert tabs.job_machine(dashboard, "jobts-job-one", "") == "pc2"

# 4. tabs.finished_today deduplicates agy-/opus-/agys- and merges collected/index.tsv
ft = tabs.finished_today(dashboard)
by_job = {x["job"]: x for x in ft}
assert len(ft) == 4, [(x["job"], x["exit"]) for x in ft]
assert by_job["agy-job-one"]["machine"] == "this-pc" and by_job["agy-job-one"]["action"] == "A1/A2"
assert by_job["opus-job-two"]["action"] == "A3"
assert by_job["jobts-job-one"]["machine"] == "pc2" and by_job["jobts-job-one"]["exit"] == "exit 0"
assert by_job["agys-job-three"]["action"] == "A5" and by_job["agys-job-three"]["branch"] == "server/agys-job-three@3333cccc"

# 5. eta.history reads recorded finish times from collected/index.tsv (10 min for jobts-job-one, 15 min for agys-job-three)
h = eta.history(_data)
assert any(k == "pc2" and s == "S" and abs(m - 10.0) < 0.1 for k, s, m in h), h
assert any(k == "agys" and s == "S" and abs(m - 15.0) < 0.1 for k, s, m in h), h

# 6. late-collected older job in sync-loop.log does NOT pollute finished_today when index.tsv shows an earlier date
dashboard.col_idx.append(dict(t=datetime(2026, 12, 4, 20, 0), job="job1", exit="exit 0", branch="", pushed="no"))
dashboard.fin_jobs.append(dict(t=dashboard.NOW, job="job1", exit="exit 0", branch="", pushed="no"))
ft2 = tabs.finished_today(dashboard)
assert "job1" not in {x["job"] for x in ft2}, [x["job"] for x in ft2]

# 7. build_times.read_train_lock detects active train proving on server and ignores STOP/PUBLISHED
open(os.path.join(_tmp, "train.lock"), "w", encoding="utf-8").write("12345\n")
open(os.path.join(_tmp, "train-status.txt"), "w", encoding="utf-8").write("10 Dec 07:31 build 174: candidate 2959839a6 (3 branches): medium on the job server\n")
tr = build_times.read_train_lock(_tmp)
assert tr and tr["build"] == 174 and tr["phase"] == "proving", tr
open(os.path.join(_tmp, "train-status.txt"), "w", encoding="utf-8").write("10 Dec 07:30 build 173: STOP: medium red\n")
assert build_times.read_train_lock(_tmp) is None

# 8. autostart_plan._find_built_branch ignores HOLD and prose mentions; _is_generic_base preserves explicit branches
import autostart_plan, landqueue, stagerule
tlines = [
    "# TRAIN START",
    "HOLD job/feat-a20 1c4ebee0a A20 wire | touches A154",
    "HOLD A36 | job/old-a36 595d01db0 | old hold",
    "A54 | job/feat-a54 ced872f14 | ready",
    "A52/A3/A62 | job/feat-a52 b7f229048 | ready",
]
assert autostart_plan._find_built_branch(tlines, "A154", "job") == ""
assert autostart_plan._find_built_branch(tlines, "A36", "job") == ""
assert autostart_plan._find_built_branch(tlines, "A54", "job") == "job/feat-a54"
assert autostart_plan._find_built_branch(tlines, "A62", "job") == "job/feat-a52"
assert autostart_plan._is_generic_base("main") and autostart_plan._is_generic_base("job/trial-173")
assert not autostart_plan._is_generic_base("job/feat-a148")

# 9. landqueue excludes layer=tooling and layer=check from build jobs and check-job detection
_tb = os.path.join(_tmp, "tooling.md")
_cb = os.path.join(_tmp, "check.md")
open(_tb, "w", encoding="utf-8").write("<!-- queue: layer=tooling builder=agy name=tool-1 action=A99 -->\n")
open(_cb, "w", encoding="utf-8").write("<!-- queue: layer=check builder=grok name=chk-1 action=A99 -->\n")
_jtsv = os.path.join(_tmp, "j2.tsv")
open(_jtsv, "w", encoding="utf-8").write(
    f"{today} 01:00\tthis-pc\tagy\ttool-1\tA99\tmain\t{_tb}\tended\n"
    f"{today} 01:05\tserver\tgrok\tchk-1\tA99\tmain\t{_cb}\tended\n"
)
assert landqueue.is_build_job("agy-tool-1", _jtsv) == (False, "")
assert landqueue.is_build_job("grok-chk-1", _jtsv) == (False, "")
assert landqueue.is_check_job("grok-chk-1", _cb) and not landqueue.is_check_job("agy-tool-1", _tb)

# 10. register_behind_evidence skips In check and active land-queue follow-ups, keeps stale Built rows
acts_be = [
    dict(id="A1", status="In check: built in build 167; awaits verdict"),
    dict(id="A2", status="Built, waiting to merge (in train 171)"),
    dict(id="A3", status="Built, waiting to merge (new slice in queue)"),
]
ld_be = [dict(actions={"A1", "A2", "A3"}, merged=171, note=False)]
lq_be = [dict(actions={"A3"}, merged=None, note=False)]
be_res = stagerule.register_behind_evidence(acts_be, ld_be, {167: "aaa", 171: "bbb"}, land_queue=lq_be)
assert [x[0] for x in be_res] == ["A2"], be_res

print("test_audit_fixes: all checks passed")
