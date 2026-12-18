#!/usr/bin/env python3
"""test_pc2_handover.py: tests for second-PC handover (collect.sh, side-checks.sh, UTF-16 log -> <job>.md,
HOLD awaiting review land-queue line, and selfcheck.py build-label check) on made-up inputs."""
import json, os, subprocess, sys, tempfile

_tmp = tempfile.mkdtemp(prefix="bl-test-pc2-handover-")
_home = os.path.join(_tmp, "home")
_out = os.path.join(_tmp, "out")
_data = os.path.join(_tmp, "data")
_q = os.path.join(_data, "job-queue")
os.makedirs(os.path.join(_q, "started"), exist_ok=True)
os.makedirs(os.path.join(_data, "collected", "jobneon-a148"), exist_ok=True)
os.makedirs(os.path.join(_data, "snapshot"), exist_ok=True)
os.makedirs(_home, exist_ok=True)
os.makedirs(_out, exist_ok=True)

env = dict(os.environ)
env.update(
    BL_CONFIG=os.path.join(_tmp, "no-config"),
    BL_HOME=_home,
    BL_OUT=_out,
    BL_DATA=_data,
    BL_QUEUE=_q,
    BL_REGISTER=os.path.join(_home, "ACTION-REGISTER.md"),
    BL_PUBLISHED_FILE=os.path.join(_home, "TAKEOVER.md"),
    BL_PLAN=os.path.join(_data, "build-plan.txt"),
    BL_PAGE=os.path.join(_data, "actions-map.html"),
    BL_ACTION_PREFIX="A",
    BL_BRANCH_PREFIX="job",
    BL_PC2_NAME="pc2",
)
os.environ.update(env)

root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(root, "scripts"))
import landqueue, selfcheck

# --- 1. UTF-16 log conversion to UTF-8 <job>.md and branch/sha extraction ---
log_path = os.path.join(_data, "collected", "jobneon-a148", "jobneon-a148.log")
md_path = os.path.join(_data, "collected", "jobneon-a148", "jobneon-a148.md")
log_content = (
    "Starting job...\r\n"
    "## Result\r\n"
    "RESULT: PASS\r\n"
    "Branch: job/neon-a148 commit abc12345\r\n"
    "## Structure\r\n"
    "none\r\n"
)
with open(log_path, "wb") as f:
    f.write(log_content.encode("utf-16"))

br, sha = landqueue.extract_report(log_path, md_path)
assert (br, sha) == ("job/neon-a148", "abc12345"), (br, sha)
assert os.path.isfile(md_path)
md_text = open(md_path, "r", encoding="utf-8").read()
assert "RESULT: PASS" in md_text and "job/neon-a148" in md_text and "\x00" not in md_text, md_text

# --- 2. jobs.tsv-based build vs check job classification ---
build_brief = os.path.join(_q, "started", "01-neon-a148.md")
check_brief = os.path.join(_q, "started", "80-rv-neon.md")
open(build_brief, "w", encoding="utf-8").write("<!-- queue: layer=foundation builder=pc2 name=neon-a148 action=A148 -->\n# Build\n")
open(check_brief, "w", encoding="utf-8").write("<!-- queue: layer=check builder=grok name=rv-neon action=A148 -->\n# Review\n")

jobs_tsv = os.path.join(_data, "jobs.tsv")
open(jobs_tsv, "w", encoding="utf-8").write("\n".join([
    f"2026-12-10 01:00\tpc2\tpc2\tneon-a148\tA148\tmain\t{build_brief}\tended",
    f"2026-12-10 01:10\tserver\tgrok\trv-neon\tA148\tmain\t{check_brief}\tended",
]) + "\n")

assert landqueue.is_build_job("jobneon-a148", jobs_tsv) == (True, "A148")
assert landqueue.is_build_job("neon-a148", jobs_tsv) == (True, "A148")
assert landqueue.is_build_job("grok-rv-neon", jobs_tsv) == (False, "")

# --- 3. side-checks.sh queues rv/ts for PC2 build job and skips check job ---
bash = os.environ.get("BL_BASH") or r"C:\Program Files\Git\bin\bash.exe"
if not os.path.isfile(bash):
    bash = "bash"
sc_path = os.path.join(root, "scripts", "side-checks.sh").replace("\\", "/")
r1 = subprocess.run([bash, sc_path, "jobneon-a148", "job/neon-a148", "abc12345"], env=env, capture_output=True, text=True)
assert r1.returncode == 0, (r1.returncode, r1.stdout, r1.stderr)
assert os.path.isfile(os.path.join(_q, "80-rv-jobneon-a148.md")), "review brief not queued for PC2 build job"
assert os.path.isfile(os.path.join(_q, "81-ts-jobneon-a148.md")), "test brief not queued for PC2 build job"
assert "action=A148" in open(os.path.join(_q, "80-rv-jobneon-a148.md"), encoding="utf-8").read()

r2 = subprocess.run([bash, sc_path, "grok-rv-neon", "job/grok-rv-neon", "def67890"], env=env, capture_output=True, text=True)
assert r2.returncode == 0
assert not os.path.exists(os.path.join(_q, "80-rv-grok-rv-neon.md")), "check job must not queue side-checks"

# --- 4. queue_collected writes HOLD line 'awaiting review' ---
lq = os.path.join(_out, "land-queue.txt")
lqd = os.path.join(_out, "land-queue-done.txt")
open(lq, "w", encoding="utf-8").write("")
open(lqd, "w", encoding="utf-8").write("")
ok, qline = landqueue.queue_collected("jobneon-a148", "exit 0", "job/neon-a148", "abc12345", md_path, lq, lqd, jobs_tsv, _home, "")
assert ok, qline
assert qline.startswith("HOLD A148 |") and "awaiting review" in qline and "queued at collection" in qline, qline

# --- 5. selfcheck.py flags build-label disagreement with build-plan.txt ---
open(os.path.join(_home, "ACTION-REGISTER.md"), "w", encoding="utf-8").write("\n".join([
    "| # | Asked | Request | Status | Who | Target | Notes |",
    "|---|---|---|---|---|---|---|",
    "| A54 | 10 Dec | Feat 54 | Open | - | build 172 (plan) | notes |",
    "| A55 | 10 Dec | Feat 55 | Open | - | build 172 (plan) | notes |",
]) + "\n")
open(os.path.join(_data, "build-plan.txt"), "w", encoding="utf-8").write("build 172 | next | A54 A55\n")
open(os.path.join(_data, "snapshot", "issues.json"), "w", encoding="utf-8").write(json.dumps([
    dict(id="i-54", title="A54: Feat 54", status="open", labels=["A54", "build-148"], created_at="2026-12-01T00:00:00Z"),
    dict(id="i-55", title="A55: Feat 55", status="open", labels=["A55", "build-172"], created_at="2026-12-01T00:00:00Z"),
]))
findings = selfcheck.checks()
bl_findings = [x for x in findings if x.startswith("build-label:")]
assert len(bl_findings) == 1 and "A54" in bl_findings[0] and "build-148" in bl_findings[0] and "build-172" in bl_findings[0], bl_findings

print("test_pc2_handover: all checks passed")
