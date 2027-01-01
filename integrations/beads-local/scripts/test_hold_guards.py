#!/usr/bin/env python3
"""Tests for all five held-work guards:
1. Wrong base rewrite (autostart_plan.py) + front-door worktree HEAD check (job.sh / run-agy.sh)
2. Proof retry on timed-out / needs-proof held lines (hold_guards.py + fix-from-checks.py + cut.lock)
3. Prerequisite published -> automatic rebase brief (hold_guards.py)
4. Stale held line (>30 min with no fix/proof) -> selfcheck.py problem named by action
5. Train conflict -> automatic rebase brief once per (branch, trial) (hold_guards.py)
"""
import json, os, shutil, stat, subprocess, sys, tempfile, time
from datetime import datetime, timedelta

SCRIPTS = os.path.dirname(os.path.abspath(__file__))
BASH = os.environ.get("BL_BASH") or shutil.which("bash") or "bash"


def run(cmd, cwd=None, env=None, check=True):
    r = subprocess.run(cmd, cwd=cwd, env=env, capture_output=True, text=True)
    if check and r.returncode != 0:
        raise AssertionError(f"cmd failed ({r.returncode}): {cmd}\nstdout: {r.stdout}\nstderr: {r.stderr}")
    return r


def run_bash(stub_bin, script, *args, env=None, check=True):
    sb = stub_bin.replace("\\", "/")
    if len(sb) >= 2 and sb[1] == ":":
        sb = "/" + sb[0].lower() + sb[2:]
    cmd = [BASH, "-c", f'export PATH="{sb}:$PATH"; exec bash "$@"', "_", script, *args]
    return run(cmd, env=env, check=check)


def git(repo, *args):
    return run(["git", "-C", repo, *args]).stdout.strip()


def make_fixture():
    tmp = tempfile.mkdtemp(prefix="bl_hold_guards_")
    home = os.path.join(tmp, "home")
    out = os.path.join(tmp, "out")
    data = os.path.join(tmp, "data")
    qdir = os.path.join(data, "job-queue")
    snap = os.path.join(data, "snapshot")
    cfg = os.path.join(tmp, "cfg")
    stub_bin = os.path.join(tmp, "bin")
    for d in (home, out, data, qdir, os.path.join(qdir, "started"), snap,
              os.path.join(cfg, "machines"), stub_bin):
        os.makedirs(d, exist_ok=True)

    reg = os.path.join(home, "ACTION-REGISTER.md")
    open(reg, "w", encoding="utf-8", newline="\n").write(
        "| A10 | 10 Dec | Prereq published | Done (build 174) | - | build 174 | - |\n"
        "| A11 | 10 Dec | Prereq still open | Open | - | build 175 (plan) | - |\n"
        "| A20 | 10 Dec | Waits for A10 | Open | - | build 175 (plan) | - |\n"
        "| A21 | 10 Dec | Waits for A10 and A11 | Open | - | build 175 (plan) | - |\n"
        "| A30 | 10 Dec | Stale held action | Open | - | build 175 (plan) | - |\n"
        "| A31 | 10 Dec | Fresh held action | Open | - | build 175 (plan) | - |\n"
        "| A40 | 10 Dec | Proof retry green | Open | - | build 175 (plan) | - |\n"
        "| A41 | 10 Dec | Proof retry red | Open | - | build 175 (plan) | - |\n"
        "| A50 | 10 Dec | Conflict branch | Open | - | build 175 (plan) | - |\n"
    )
    open(os.path.join(home, "TAKEOVER.md"), "w", encoding="utf-8", newline="\n").write(
        "- PUBLISHED build 174 = abc123456 (10 Dec 08:00)\n"
    )
    issues = [
        {"id": "bl-10", "title": "A10: prereq", "status": "closed", "labels": []},
        {"id": "bl-11", "title": "A11: open prereq", "status": "open", "labels": []},
        {"id": "bl-20", "title": "A20: waits A10", "status": "open", "labels": [],
         "dependencies": [{"type": "blocks", "issue_id": "bl-20", "depends_on_id": "bl-10"}]},
        {"id": "bl-21", "title": "A21: waits A10+A11", "status": "open", "labels": [],
         "dependencies": [
             {"type": "blocks", "issue_id": "bl-21", "depends_on_id": "bl-10"},
             {"type": "blocks", "issue_id": "bl-21", "depends_on_id": "bl-11"},
         ]},
    ]
    open(os.path.join(snap, "issues.json"), "w", encoding="utf-8").write(json.dumps(issues))
    open(os.path.join(data, "jobs.tsv"), "w", encoding="utf-8").write("")
    open(os.path.join(data, "running.tsv"), "w", encoding="utf-8").write("host,kind,name\n")
    open(os.path.join(out, "land-queue-done.txt"), "w", encoding="utf-8").write(
        "A10 | feat/a10-done 1111111 | merged in build 174\n"
    )
    open(os.path.join(cfg, "machines", "this-pc.env"), "w", encoding="utf-8", newline="\n").write(
        f"BL_HOME={home.replace(os.sep, '/')}\n"
        f"BL_OUT={out.replace(os.sep, '/')}\n"
        f"BL_DATA={data.replace(os.sep, '/')}\n"
        f"BL_REGISTER={reg.replace(os.sep, '/')}\n"
        f"BL_BRANCH_PREFIX=feat\n"
        f"BL_SERVER=stub-server\n"
        f"BL_SERVER_JOBS=jobs\n"
        f"BL_SSH_KEY=/dev/null\n"
        f"BL_PC2_NAME=pc2\n"
    )
    open(os.path.join(cfg, "machines", "pc2.env"), "w", encoding="utf-8", newline="\n").write("BL_JOBS=C:/jobs\n")
    env = os.environ.copy()
    env.update(
        BL_CONFIG=cfg, BL_PATHS_MACHINE="this-pc", BL_HOME=home, BL_OUT=out, BL_DATA=data,
        BL_REGISTER=reg, BL_QUEUE=qdir, BL_LANDQ=os.path.join(out, "land-queue.txt"),
        BL_BRANCH_PREFIX="feat", BL_FIX_BUILDER="agys", BL_SERVER="stub-server",
        BL_SSH_KEY="/dev/null", BL_PC2_NAME="pc2", JOB_HOST="", JOB_SIZE="S", JOB_SIZE_WHY="test",
    )
    return tmp, home, out, data, qdir, stub_bin, env


def test_1_wrong_base_and_head_guard():
    tmp, home, out, data, qdir, stub_bin, env = make_fixture()
    try:
        lq = os.path.join(out, "land-queue.txt")
        # A11 has a HOLD line, a # KEPT line, and NO waiting line -> must NOT be chosen as built branch
        open(lq, "w", encoding="utf-8", newline="\n").write(
            "# TRAIN START\n"
            "HOLD A11 | feat/a11-held 1111111 | held\n"
            "# KEPT: A11 | feat/a11-kept 2222222 | old\n"
        )
        b_spec = os.path.join(qdir, "01-spec.md")
        open(b_spec, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=feature builder=agys name=spec-a21 action=A21 size=S why="t" touches=src/x.ts base=feat/my-specific -->\n# Body\n'
        )
        b_gen = os.path.join(qdir, "02-gen.md")
        open(b_gen, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=feature builder=agys name=gen-a21 action=A21 size=S why="t" touches=src/clash.ts base=feat/trial-174 -->\n# Body\n'
        )
        livef = os.path.join(qdir, ".livefiles")
        open(livef, "w", encoding="utf-8").write("agys-other src/clash.ts\n")
        open(os.path.join(data, "jobs.tsv"), "w", encoding="utf-8").write(
            "2026-12-10 08:00\tserver\tagys\tother\tA30\tfeat/other\tb.md\trunning\n"
        )
        # First pass: A11 only has HOLD and # KEPT -> both held waiting for A11, neither rewritten
        r = run([sys.executable, os.path.join(SCRIPTS, "autostart_plan.py"), qdir,
                 os.path.join(data, "jobs.tsv"), livef], env=env)
        assert r.stdout.strip() == "", f"expected nothing started, got {r.stdout}"
        assert "base=feat/my-specific" in open(b_spec).readline()
        assert "base=feat/trial-174" in open(b_gen).readline()

        # Now add a waiting, non-HOLD, non-# KEPT line for A11
        with open(lq, "a", encoding="utf-8", newline="\n") as fh:
            fh.write("A11 | feat/a11-ready 3333333 | ready\n")

        # Real run: b_spec starts with its specific base untouched; b_gen is held by conflict gate -> base NOT rewritten on disk!
        r2 = run([sys.executable, os.path.join(SCRIPTS, "autostart_plan.py"), qdir,
                  os.path.join(data, "jobs.tsv"), livef], env=env)
        assert "spec-a21" in r2.stdout and "feat/my-specific" in r2.stdout, r2.stdout
        assert "base=feat/my-specific" in open(b_spec).readline(), "specific base was rewritten!"
        assert "base=feat/trial-174" in open(b_gen).readline(), "held brief had its base mutated on disk!"

        # Clear conflict: now b_gen passes all gates and generic base IS rewritten to feat/a11-ready
        open(livef, "w", encoding="utf-8").write("")
        r3 = run([sys.executable, os.path.join(SCRIPTS, "autostart_plan.py"), qdir,
                  os.path.join(data, "jobs.tsv"), livef], env=env)
        assert "gen-a21" in r3.stdout and "feat/a11-ready" in r3.stdout, r3.stdout
        assert "base=feat/a11-ready" in open(b_gen).readline(), "generic base was not rewritten when starting!"

        # Front-door HEAD check: job.sh + run-agy.sh refuses when worktree HEAD does NOT contain base
        server_git = os.path.join(tmp, "server.git")
        local_repo = os.path.join(tmp, "repo")
        wt_dir = os.path.join(tmp, "wt")
        run(["git", "init", "--bare", server_git])
        run(["git", "init", local_repo])
        git(local_repo, "config", "user.email", "t@example.com")
        git(local_repo, "config", "user.name", "Test")
        open(os.path.join(local_repo, "f.txt"), "w").write("v1\n")
        git(local_repo, "add", "f.txt")
        git(local_repo, "commit", "-q", "-m", "v1")
        git(local_repo, "branch", "-M", "main")
        git(local_repo, "checkout", "-q", "-b", "feat/old")
        open(os.path.join(local_repo, "old.txt"), "w").write("old\n")
        git(local_repo, "add", "old.txt")
        git(local_repo, "commit", "-q", "-m", "old")
        git(local_repo, "checkout", "-q", "main")
        git(local_repo, "checkout", "-q", "-b", "feat/new")
        open(os.path.join(local_repo, "new.txt"), "w").write("new\n")
        git(local_repo, "add", "new.txt")
        git(local_repo, "commit", "-q", "-m", "new")
        git(local_repo, "push", "-q", server_git, "main", "feat/old", "feat/new")

        # Pre-create stale worktree at feat/old for job name "stale-wt"
        os.makedirs(wt_dir, exist_ok=True)
        git(local_repo, "worktree", "add", "-q", "-b", "claude/agy-stale-wt",
            os.path.join(wt_dir, "agy-stale-wt"), "feat/old")

        for tool in ("ssh", "scp", "agy"):
            p = os.path.join(stub_bin, tool)
            open(p, "w", encoding="utf-8", newline="\n").write("#!/usr/bin/env bash\nexit 0\n")
            os.chmod(p, os.stat(p).st_mode | stat.S_IEXEC)

        brief = os.path.join(tmp, "b.md")
        open(brief, "w", encoding="utf-8").write("Paths on this computer\nTest\n")
        agy_env = dict(env, BL_LOCAL_REPO=local_repo, BL_SERVER_GIT=server_git.replace(os.sep, "/"),
                       AGY_REPO=local_repo, AGY_WT=wt_dir, AGY_EXE=os.path.join(stub_bin, "agy"))
        r_ref = run_bash(stub_bin, os.path.join(SCRIPTS, "job.sh"), "start", "agy",
                         "stale-wt", "A20", "feat/new", brief, env=agy_env, check=False)
        assert r_ref.returncode == 2, f"expected refusal rc=2, got {r_ref.returncode}\n{r_ref.stderr}"
        assert "does not contain base" in r_ref.stderr, r_ref.stderr
        assert "stale-wt\tfeat/new\t" in open(os.path.join(data, "start-refusals.tsv")).read()
        assert "FAILED-TO-START" in open(os.path.join(data, "jobs.tsv")).read()
        print("test_1_wrong_base_and_head_guard: ok")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def test_2_proof_retry():
    tmp, home, out, data, qdir, stub_bin, env = make_fixture()
    try:
        lq = os.path.join(out, "land-queue.txt")
        open(lq, "w", encoding="utf-8", newline="\n").write(
            "# TRAIN START\n"
            "HOLD A40 | feat/a40-green 4040404 | timed out waiting for queued medium, needs proof | audit 10 Dec 01:20\n"
            "HOLD A41 | feat/a41-red 4141414 | quick green, needs server medium | audit 10 Dec 01:20\n"
        )
        # Stub gate-branch.sh: green for feat/a40-green, red for feat/a41-red (touching undo file -> opus)
        gate = os.path.join(out, "gate-branch.sh")
        open(gate, "w", encoding="utf-8", newline="\n").write(
            "#!/usr/bin/env bash\n"
            "br=$1; tr=$2\n"
            "if [ \"$br\" = \"feat/a40-green\" ]; then\n"
            "  echo \"GATE: PASS $br 4040404 merged m1 on $tr@abc steps merge=ok tsc=ok proof(medium)=ok\"\n"
            "  exit 0\n"
            "else\n"
            "  echo \"  proof: failed in src/editor/workspace/undoHistory/x.ts\"\n"
            "  echo \"GATE: FAIL $br 4141414 merged m2 on $tr@abc steps merge=ok tsc=ok proof(medium)=FAIL\"\n"
            "  exit 1\n"
            "fi\n"
        )
        os.chmod(gate, os.stat(gate).st_mode | stat.S_IEXEC)
        env2 = dict(env, BL_GATE_BRANCH_CMD=gate, BL_PROOF_SYNC="1")

        # While cut.lock is held by live process (our own pid) in phase=checks -> MUST NOT run
        lock = os.path.join(out, "cut.lock")
        open(lock, "w", encoding="utf-8").write(f"pid={os.getpid()}\nwinpid={os.getpid()}\nphase=checks\n")
        r_blk = run([sys.executable, os.path.join(SCRIPTS, "hold_guards.py"), "sync", "--sync-proof"], env=env2)
        assert "nothing new" in r_blk.stdout, r_blk.stdout
        os.remove(lock)

        # Round 1: runs ONLY A40 (one at a time), green -> lifts HOLD with "medium green at 4040404 on feat/trial-174"
        r1 = run([sys.executable, os.path.join(SCRIPTS, "hold_guards.py"), "sync", "--sync-proof"], env=env2)
        assert "proof GREEN" in r1.stdout, r1.stdout
        text1 = open(lq, encoding="utf-8").read()
        assert "\nA40 | feat/a40-green 4040404 |" in text1, text1
        assert "medium green at 4040404 on feat/trial-174" in text1, text1
        assert "\nHOLD A41 |" in text1 and "medium red" not in text1, "must run one at a time!"
        assert not os.path.exists(lock), "cut.lock was not released"

        # Round 2: runs A41, red -> keeps HOLD, adds reason, queues fix brief via fix-from-checks (opus for undo file)
        r2 = run([sys.executable, os.path.join(SCRIPTS, "hold_guards.py"), "sync", "--sync-proof"], env=env2)
        assert "proof RED" in r2.stdout, r2.stdout
        text2 = open(lq, encoding="utf-8").read()
        assert "\nHOLD A41 |" in text2 and "medium red on feat/trial-174" in text2, text2
        fixes = [f for f in os.listdir(qdir) if f.startswith("05-fix-proof-")]
        assert len(fixes) == 1, fixes
        hdr = open(os.path.join(qdir, fixes[0]), encoding="utf-8").readline()
        assert "builder=opus" in hdr and "layer=fix" in hdr and "base=feat/a41-red" in hdr, hdr
        print("test_2_proof_retry: ok")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def test_3_prereq_published():
    tmp, home, out, data, qdir, stub_bin, env = make_fixture()
    try:
        lq = os.path.join(out, "land-queue.txt")
        open(lq, "w", encoding="utf-8", newline="\n").write(
            "# TRAIN START\n"
            "HOLD A20 | feat/a20-old 2020202 | held: waits for A10; merges after A10 | 10 Dec 02:10\n"
            "HOLD A21 | feat/a21-old 2121212 | held: waits for A10 and A11 | 10 Dec 02:10\n"
        )
        r = run([sys.executable, os.path.join(SCRIPTS, "hold_guards.py"), "sync"], env=env)
        assert "queued rebase a20-on-174" in r.stdout, r.stdout
        briefs = [f for f in os.listdir(qdir) if f.endswith(".md")]
        assert briefs == ["02-a20-on-174.md"], briefs
        hdr = open(os.path.join(qdir, briefs[0]), encoding="utf-8").readline()
        assert "layer=fix" in hdr and "builder=agys" in hdr and "base=feat/trial-174" in hdr and "overlap=ok" in hdr, hdr
        # Second round is idempotent
        r2 = run([sys.executable, os.path.join(SCRIPTS, "hold_guards.py"), "sync"], env=env)
        assert "nothing new" in r2.stdout, r2.stdout
        print("test_3_prereq_published: ok")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def test_4_selfcheck_held_problems():
    tmp, home, out, data, qdir, stub_bin, env = make_fixture()
    try:
        old_ts = (datetime.now() - timedelta(minutes=45)).strftime("%d %b %H:%M").lstrip("0")
        fresh_ts = (datetime.now() - timedelta(minutes=5)).strftime("%d %b %H:%M").lstrip("0")
        lq = os.path.join(out, "land-queue.txt")
        open(lq, "w", encoding="utf-8", newline="\n").write(
            "# TRAIN START\n"
            f"HOLD A30 | feat/a30-stale 3030303 | waiting | lead {old_ts}: needs fix\n"
            f"HOLD A31 | feat/a31-fresh 3131313 | waiting | lead {fresh_ts}: just held\n"
            f"HOLD A40 | feat/a40-queued 4040404 | waiting | lead {old_ts}: has queued fix\n"
            f"HOLD A41 | feat/a41-proving 4141414 | waiting | lead {old_ts}: proof running\n"
        )
        # Queue a fix for A40
        open(os.path.join(qdir, "05-fix-a40.md"), "w", encoding="utf-8").write(
            "<!-- queue: layer=fix builder=agys name=fix-a40 action=A40 size=S base=feat/a40-queued -->\n"
        )
        # Mark proof running for A41 (alive pid = current process)
        open(os.path.join(data, "proof-retry.state"), "w", encoding="utf-8").write(
            json.dumps({"pid": os.getpid(), "branch": "feat/a41-proving", "action": "A41"})
        )
        r = run([sys.executable, "-c",
                 f"import sys; sys.path.insert(0, {SCRIPTS!r}); import selfcheck; print('\\n'.join(selfcheck.checks()))"],
                env=env)
        held_lines = [l for l in r.stdout.splitlines() if l.startswith("held:")]
        assert len(held_lines) == 1 and "held: A30:" in held_lines[0], f"unexpected held findings: {held_lines}"
        print("test_4_selfcheck_held_problems: ok")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def test_5_train_conflict_rebase():
    tmp, home, out, data, qdir, stub_bin, env = make_fixture()
    try:
        lq = os.path.join(out, "land-queue.txt")
        open(lq, "w", encoding="utf-8", newline="\n").write(
            "# TRAIN START\n"
            "A50 | feat/a50-conflict 5050505 | some feature\n"
        )
        r1 = run([sys.executable, os.path.join(SCRIPTS, "hold_guards.py"),
                  "conflict-rebase", "feat/a50-conflict", "feat/trial-175",
                  "--queue", qdir, "--land", lq], env=env)
        assert "queued rebase a50-on-175" in r1.stdout, r1.stdout
        bf = os.path.join(qdir, "02-a50-on-175.md")
        assert os.path.isfile(bf)
        hdr = open(bf, encoding="utf-8").readline()
        assert "layer=fix" in hdr and "builder=agys" in hdr and "base=feat/trial-175" in hdr and "rebase-of=feat/a50-conflict" in hdr, hdr
        assert "HOLD A50 |" in open(lq, encoding="utf-8").read()
        # Idempotent for same (branch, trial)
        r2 = run([sys.executable, os.path.join(SCRIPTS, "hold_guards.py"),
                  "conflict-rebase", "feat/a50-conflict", "feat/trial-175",
                  "--queue", qdir, "--land", lq], env=env)
        assert "already queued" in r2.stdout, r2.stdout
        print("test_5_train_conflict_rebase: ok")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def main():
    test_1_wrong_base_and_head_guard()
    test_2_proof_retry()
    test_3_prereq_published()
    test_4_selfcheck_held_problems()
    test_5_train_conflict_rebase()
    print("test_hold_guards: all checks passed")


if __name__ == "__main__":
    main()
