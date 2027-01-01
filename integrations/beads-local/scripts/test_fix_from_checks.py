"""fix-from-checks.py: a review with HIGH/MEDIUM findings on a branch still in the land queue becomes one fix brief and a HOLD;
a clean review, a branch no longer queued, or a review already covered by a brief write nothing."""
import os, subprocess, sys, tempfile
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))
d = tempfile.mkdtemp()
q = os.path.join(d, "job-queue"); os.makedirs(os.path.join(q, "started"))
data = os.path.join(d, "data"); os.makedirs(os.path.join(data, "collected"))
now = datetime.now().strftime("%Y-%m-%d %H:%M")

def review(job, src, branch, act, text):
    open(os.path.join(q, "started", f"80-rv-{src}.md"), "w").write(
        f"<!-- queue: layer=check builder=grok name=rv-{src} action={act} size=S base={branch} -->\n# Review\n")
    os.makedirs(os.path.join(data, "collected", job))
    open(os.path.join(data, "collected", job, f"{job}.md"), "w").write(text)
    return f"{now}\t{job}\texit 0\tserver/{job}@abc\tyes\n"

idx = review("grok-rv-x-a1", "x-a1", "claude/x-a1", "A1", "## High\n**1.** `src/editor/workspace/undoHistory/a.ts:3` bad\n## Medium\nm\n")
idx += review("grok-rv-x-a2", "x-a2", "claude/x-a2", "A2", "## Findings\nNo findings.\n" + "Checked the diff against its base; nothing to report. " * 6)
idx += review("grok-rv-x-a3", "x-a3", "claude/x-a3", "A3", "### MEDIUM - x\n`src/a.ts:1`\n")          # branch not queued
idx += review("grok-rv-x-a4", "x-a4", "claude/x-a4", "A4", "### MEDIUM - y\n`src/b.ts:1`\n")          # already covered
idx += review("grok-rv-x-a5", "x-a5", "claude/x-a5", "A5", "**MEDIUM.** `src/c.ts:9` z\n")
open(os.path.join(data, "collected", "index.tsv"), "w").write(idx)
open(os.path.join(q, "09-lead-fix.md"), "w").write("<!-- queue: layer=foundation builder=agys name=lf action=A4 base=claude/other -->\nRead grok-rv-x-a4.md\n")
lq = os.path.join(d, "land-queue.txt")
open(lq, "w").write("# TRAIN START\nA1 | claude/x-a1 111 | one\nHOLD A2 | claude/x-a2 222 | queued at collection, awaiting review\nA4 | claude/x-a4 444 | four\nHOLD A5 | claude/x-a5 555 | five\n")
idx += review("grok-rv-x-a6", "x-a6", "claude/x-a6", "A6", "### HIGH - w\n`src/d.ts:1`\n")           # action busy
open(os.path.join(data, "collected", "index.tsv"), "w").write(idx)
open(os.path.join(lq), "a").write("A6 | claude/x-a6 666 | six\n")
open(os.path.join(data, "jobs.tsv"), "w").write(f"{now}\tserver\topus\topus-a6-other\tA6\tclaude/other\tb.md\tstarted\n"
                                               f"{now}\tserver\tgrok\tgrok-rv-x-a1\tA1\tclaude/x-a1\tr.md\tstarted\n")
env = dict(os.environ, BL_DATA=data, BL_QUEUE=q, BL_LANDQ=lq, BL_FIX_BUILDER="agys")
out = subprocess.run([sys.executable, os.path.join(HERE, "fix-from-checks.py")], env=env, capture_output=True, text=True).stdout
written = sorted(f for f in os.listdir(q) if f.startswith("05-"))
assert written == ["05-fix-x-a1.md", "05-fix-x-a5.md"], (written, out)
h1 = open(os.path.join(q, "05-fix-x-a1.md")).readline()
assert "builder=opus" in h1 and "base=claude/x-a1" in h1 and "layer=fix" in h1 and "overlap=ok" in h1, h1   # undo file -> opus
h5 = open(os.path.join(q, "05-fix-x-a5.md")).readline()
assert "builder=agys" in h5 and "touches=src/c.ts" in h5, h5
land = open(lq).read()
assert "HOLD A1 | claude/x-a1 111 | one | auto" in land and "\nA2 | claude/x-a2 222 | queued at collection, awaiting review | auto" in land and "HOLD A2" not in land and "\nA4 | claude/x-a4" in land, land
assert land.count("HOLD A5") == 1, land
# a second round writes nothing new
out2 = subprocess.run([sys.executable, os.path.join(HERE, "fix-from-checks.py")], env=env, capture_output=True, text=True).stdout
assert "nothing new" in out2, out2
print("test_fix_from_checks: ok")
