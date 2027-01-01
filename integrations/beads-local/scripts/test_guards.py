#!/usr/bin/env python3
"""test_guards.py: unit tests for the five Beads Local guards (issues 15, 16, 17, 21, 23) on made-up inputs."""
import os, subprocess, sys, tempfile
from datetime import datetime, timedelta

_tmp = tempfile.mkdtemp(prefix="bl-test-guards-")
_home = os.path.join(_tmp, "home")
_out = os.path.join(_tmp, "out")
_data = os.path.join(_tmp, "data")
_q = os.path.join(_data, "job-queue")
os.makedirs(os.path.join(_q, "started"), exist_ok=True)
os.makedirs(os.path.join(_data, "collected"), exist_ok=True)
os.makedirs(os.path.join(_data, "snapshot"), exist_ok=True)
os.makedirs(_home, exist_ok=True)
os.makedirs(_out, exist_ok=True)

os.environ.update(
    BL_CONFIG=os.path.join(_tmp, "no-config"),
    BL_HOME=_home,
    BL_OUT=_out,
    BL_DATA=_data,
    BL_QUEUE=_q,
    BL_REGISTER=os.path.join(_home, "ACTION-REGISTER.md"),
    BL_PUBLISHED_FILE=os.path.join(_home, "TAKEOVER.md"),
    BL_ACTION_PREFIX="A",
    BL_BRANCH_PREFIX="job",
    BL_PC2_NAME="pc2",
)

root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(root, "scripts"))

import stagerule, landqueue, alerts, foundation, reassess

def git(*args):
    r = subprocess.run(["git", "-C", _home, *args], capture_output=True, text=True, check=True)
    return r.stdout.strip()

# Set up a tiny real git repo for ancestor checks
git("init", "-b", "main")
git("config", "user.email", "test@example.com")
git("config", "user.name", "Test")
open(os.path.join(_home, "f.txt"), "w").write("base\n")
git("add", "f.txt"); git("commit", "-m", "base")
git("checkout", "-b", "job/merged-feat")
open(os.path.join(_home, "m.txt"), "w").write("m\n")
git("add", "m.txt"); git("commit", "-m", "merged feat")
sha_merged = git("rev-parse", "--short=9", "HEAD")

git("checkout", "main")
git("merge", "--no-ff", "job/merged-feat", "-m", "publish build 200")
sha_pub = git("rev-parse", "--short=9", "HEAD")

git("checkout", "-b", "job/unmerged-feat")
open(os.path.join(_home, "u.txt"), "w").write("u\n")
git("add", "u.txt"); git("commit", "-m", "unmerged feat")
sha_unmerged = git("rev-parse", "--short=9", "HEAD")

git("checkout", "main")
open(os.path.join(_home, "TAKEOVER.md"), "w", encoding="utf-8").write(
    f"- PUBLISHED build 200 = {sha_pub} (10 Dec 01:00; ok)\n"
)

# --- 1. Publish sweep (issue 15) ---
lq = os.path.join(_out, "land-queue.txt")
lqd = os.path.join(_out, "land-queue-done.txt")
open(lq, "w", encoding="utf-8").write("\n".join([
    "# comment line kept",
    f"HOLD A1 | job/merged-feat {sha_merged} | held even if ancestor",
    f"A2 | job/merged-feat {sha_merged} | ready to sweep",
    f"A3 | job/unmerged-feat {sha_unmerged} | still waiting",
]) + "\n")
open(lqd, "w", encoding="utf-8").write("")

r1 = landqueue.sweep(lq, lqd, repo=_home)
assert len(r1["moved"]) == 1 and "merged in build 200" in r1["moved"][0], r1
lq_after = open(lq, encoding="utf-8").read()
lqd_after = open(lqd, encoding="utf-8").read()
assert "# comment line kept" in lq_after
assert f"HOLD A1 | job/merged-feat {sha_merged}" in lq_after
assert f"A3 | job/unmerged-feat {sha_unmerged}" in lq_after
assert "A2 |" not in lq_after and f"A2 | job/merged-feat {sha_merged}" in lqd_after
# Idempotent second run
r2 = landqueue.sweep(lq, lqd, repo=_home)
assert len(r2["moved"]) == 0, r2

# --- 2. Orphan branches & collection queueing (issue 16) ---
today = datetime.now().strftime("%Y-%m-%d")
open(os.path.join(_data, "jobs.tsv"), "w", encoding="utf-8").write("\n".join([
    f"{today} 00:10\tserver\tagy\torphan-one\tA10\tmain\t/b/o1.md\tended",
    f"{today} 00:12\tserver\tagy\tmerged-feat\tA2\tmain\t/b/m1.md\tended",
    f"{today} 00:14\tserver\tgrok\tcheck-one\tA10\tmain\t{_q}/started/check1.md\tended",
]) + "\n")
open(os.path.join(_q, "started", "check1.md"), "w", encoding="utf-8").write(
    "<!-- queue: layer=check builder=grok name=check-one action=A10 -->\n"
)
open(os.path.join(_data, "collected", "index.tsv"), "w", encoding="utf-8").write("\n".join([
    f"{today} 00:20\tagy-orphan-one\texit 0\tserver/agy-orphan-one@{sha_unmerged}\tyes",
    f"{today} 00:21\tagy-merged-feat\texit 0\tserver/agy-merged-feat@{sha_merged}\tyes",
    f"{today} 00:22\tgrok-check-one\texit 0\tserver/grok-check-one@deadbeef1\tyes",
]) + "\n")

# Create another unmerged commit not in land-queue
git("checkout", "-b", "job/agy-orphan-one")
open(os.path.join(_home, "o.txt"), "w").write("o\n")
git("add", "o.txt"); git("commit", "-m", "orphan")
sha_orphan = git("rev-parse", "--short=9", "HEAD")
git("checkout", "main")
open(os.path.join(_data, "collected", "index.tsv"), "w", encoding="utf-8").write("\n".join([
    f"{today} 00:20\tagy-orphan-one\texit 0\tserver/agy-orphan-one@{sha_orphan}\tyes",
    f"{today} 00:21\tagy-merged-feat\texit 0\tserver/agy-merged-feat@{sha_merged}\tyes",
    f"{today} 00:22\tgrok-check-one\texit 0\tserver/grok-check-one@deadbeef1\tyes",
]) + "\n")

orphans = landqueue.orphan_branches(data_dir=_data, queue_path=lq, done_path=lqd, repo=_home, pub_sha=sha_pub)
assert [o["job"] for o in orphans] == ["agy-orphan-one"], orphans

# queue_collected refuses ambiguous result (exit 1 or missing sha in report)
rep = os.path.join(_data, "collected", "agy-orphan-one.md")
open(rep, "w", encoding="utf-8").write(f"RESULT: ok\nBranch: job/agy-orphan-one commit {sha_orphan}\n")
ok_bad, _ = landqueue.queue_collected("agy-orphan-one", "exit 1", "job/agy-orphan-one", sha_orphan, rep, lq, lqd, os.path.join(_data, "jobs.tsv"), _home, sha_pub)
assert not ok_bad
ok_good, qline = landqueue.queue_collected("agy-orphan-one", "exit 0", "job/agy-orphan-one", sha_orphan, rep, lq, lqd, os.path.join(_data, "jobs.tsv"), _home, sha_pub)
assert ok_good and "queued at collection" in qline and "A10 |" in qline, (ok_good, qline)
# Duplicate suppressed, and orphan now cleared
ok_dup, _ = landqueue.queue_collected("agy-orphan-one", "exit 0", "job/agy-orphan-one", sha_orphan, rep, lq, lqd, os.path.join(_data, "jobs.tsv"), _home, sha_pub)
assert not ok_dup
assert landqueue.orphan_branches(data_dir=_data, queue_path=lq, done_path=lqd, repo=_home, pub_sha=sha_pub) == []

# --- 3. Register behind evidence & cell control-char guard (issue 17) ---
reg_path = os.path.join(_home, "ACTION-REGISTER.md")
open(reg_path, "w", encoding="utf-8").write("\n".join([
    "| # | Asked | Request | Status | Who | Target | Notes |",
    "|---|---|---|---|---|---|---|",
    "| A2 | 10 Dec | Feat A | Built, waiting | Lead | build 201 | notes |",
    "| A4 | 10 Dec | Feat B | In build 200 | Lead | build 201 | notes |",
    "| A5 | 10 Dec | Feat C | Partial (partly in build 200) | Lead | build 201 | notes |",
    "| A6 | 10 Dec | Feat D | Done (published in build 200) | Lead | build 200 | notes |",
]) + "\n")
_, acts, *_ = stagerule.parse_register(reg_path)
pubs = stagerule.published_builds(path=os.path.join(_home, "TAKEOVER.md"))
ld = stagerule.parse_land(lqd)
behind = stagerule.register_behind_evidence(acts, ld, pubs)
assert [a for a, _ in behind] == ["A2", "A4"], behind

for bad in ("line1\nline2", "has\rcr", "has\x07bell", "has\x0bvt"):
    try:
        stagerule.check_register_cell(bad, "test")
        assert False, f"expected ValueError for {bad!r}"
    except ValueError:
        pass
assert stagerule.check_register_cell("clean cell 123") == "clean cell 123"
try:
    reassess.write_register("A2", {"status": "bad\nline", "entry": "ok"}, "")
    assert False, "expected write_register to refuse newline"
except ValueError:
    pass

# --- 4. Sync-loop alerts & thin waiter (issue 21) ---
t0 = datetime(2026, 12, 10, 1, 0)
open(os.path.join(_data, "running.tsv"), "w", encoding="utf-8").write("time,machine,job,started,action\n2026-12-10 01:00,server,prove:job/x:medium,00:55,A1\n")
open(os.path.join(_data, "selfcheck.txt"), "w", encoding="utf-8").write("2026-12-10 01:00\nOK\n")
# First round seeds baseline
assert alerts.check_round(_data, _out, now=t0, check_ssh=False) == []
# Second round: job ends, proof finishes, selfcheck adds finding, replan due, pc2 idle (1st check)
open(os.path.join(_data, "jobs.tsv"), "a", encoding="utf-8").write(f"{today} 01:01\tserver\tagy\tnew-job\tA9\tmain\t/b/n.md\tended\n")
open(os.path.join(_data, "running.tsv"), "w", encoding="utf-8").write("time,machine,job,started,action\n")
open(os.path.join(_data, "selfcheck.txt"), "w", encoding="utf-8").write("2026-12-10 01:05\nplan: A99 missing\n")
open(os.path.join(_data, ".replan-due"), "w", encoding="utf-8").write("build 200 published")
got = alerts.check_round(_data, _out, now=t0 + timedelta(minutes=5), check_ssh=False,
                         verdict_fn=lambda _p: "Tier 2 (medium) passed")
assert any("job ended: new-job" in x for x in got), got
assert any("proof finished: job/x:medium" in x for x in got), got
assert any("selfcheck: plan: A99 missing" in x for x in got), got
assert any("replan: build 200 published" in x for x in got), got
# Third round: pc2 idle 2nd consecutive check -> idle alert
got2 = alerts.check_round(_data, _out, now=t0 + timedelta(minutes=8), check_ssh=False)
assert any("idle: pc2" in x for x in got2), got2
# Age check: 10 min -> < 30; 40 min -> > 30
cnt, age10 = alerts.oldest_unseen_age_min(_data, now=t0 + timedelta(minutes=15))
assert cnt >= 5 and age10 < 30, (cnt, age10)
cnt, age40 = alerts.oldest_unseen_age_min(_data, now=t0 + timedelta(minutes=45))
assert cnt >= 5 and age40 > 30, (cnt, age40)
# Thin reader prints unseen and marks seen
seen = alerts.read_unseen(_data)
assert len(seen) == cnt
assert alerts.read_unseen(_data) == []
assert alerts.oldest_unseen_age_min(_data, now=t0 + timedelta(minutes=60)) == (0, None)

# --- 5. One foundation gate rule (issue 23) ---
open(os.path.join(_q, "01-found.md"), "w", encoding="utf-8").write(
    "<!-- queue: layer=foundation builder=opus name=f1 action=A10/A11 touches=src/core,src/store.ts -->\n"
)
assert foundation.clash("src/ui/panel.ts", ["A11"], _q) == ""
assert foundation.clash("src/core/index.ts", ["A11"], _q) == "A11:src/core"
assert foundation.clash("", ["A11"], _q) == "no touches= on the feature"
assert foundation.clash("unknown-area", ["A11"], _q) == "no touches= on the feature"
assert foundation.clash("src/core/index.ts", [], _q) == ""
cli = subprocess.run([sys.executable, os.path.join(root, "scripts", "foundation.py"), "clash", "src/core/a.ts", "A11", _q],
                     capture_output=True, text=True, check=True).stdout.strip()
assert cli == "A11:src/core", cli

print("test_guards: all checks passed")
