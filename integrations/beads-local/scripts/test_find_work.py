#!/usr/bin/env python3
"""Tests for Beads Local self-service work finding (items 6-8):
6. Idle second PC spillover (autostart_plan.py): waiting Neon briefs move to free PC2 build folders; busy folders & opus skipped.
7. Open work nobody is on (find_work.py + selfcheck.py + alerts.py + tabs.py): unclaimed count/list + automatic GAP fix briefs.
8. Live post-start wrong-base stop (job.sh + autostart.sh): server (git merge-base + pkill) and PC2 (remote runner + taskkill)
   stop the wrong-base job at once and mark the brief *.wrong-base.failed.
"""
import base64, json, os, shutil, stat, subprocess, sys, tempfile

SCRIPTS = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(SCRIPTS)
PAGES = os.path.join(ROOT, "pages")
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


def make_fixture():
    tmp = tempfile.mkdtemp(prefix="bl_find_work_")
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
        "| A10 | 10 Dec | Done action | Done (build 174) | - | build 174 | - |\n"
        "| A11 | 10 Dec | Standing rule | Standing | - | - | - |\n"
        "| A20 | 10 Dec | Has brief | Open | - | build 175 (plan) | - |\n"
        "| A21 | 10 Dec | Has running job | Open | - | build 175 (plan) | - |\n"
        "| A22 | 10 Dec | In land queue | Open | - | build 175 (plan) | - |\n"
        "| A23 | 10 Dec | Truly unclaimed | Open | - | build 175 (plan) | - |\n"
        "| A24 | 10 Dec | Gap action | In check: L99 window verdict GAP on build 171 (status line wrong) | - | build 175 (plan) | - |\n"
    )
    open(os.path.join(home, "TAKEOVER.md"), "w", encoding="utf-8", newline="\n").write(
        "- PUBLISHED build 174 = abc123456 (10 Dec 08:00)\n"
    )
    open(os.path.join(snap, "issues.json"), "w", encoding="utf-8").write("[]")
    open(os.path.join(data, "jobs.tsv"), "w", encoding="utf-8").write("")
    open(os.path.join(data, "running.tsv"), "w", encoding="utf-8").write("host,kind,name\n")
    open(os.path.join(out, "land-queue.txt"), "w", encoding="utf-8").write("# TRAIN START\n")
    open(os.path.join(out, "land-queue-done.txt"), "w", encoding="utf-8").write("")
    open(os.path.join(cfg, "machines", "this-pc.env"), "w", encoding="utf-8", newline="\n").write(
        f"BL_HOME={home.replace(os.sep, '/')}\n"
        f"BL_OUT={out.replace(os.sep, '/')}\n"
        f"BL_DATA={data.replace(os.sep, '/')}\n"
        f"BL_REGISTER={reg.replace(os.sep, '/')}\n"
        "BL_BRANCH_PREFIX=feat\n"
        "BL_GIT_REMOTE=origin\n"
        "BL_SERVER=stub-server\n"
        "BL_SERVER_JOBS=jobs\n"
        "BL_SSH_KEY=/dev/null\n"
        "BL_PC2=stub-pc2\n"
        "BL_PC2_KEY=/dev/null\n"
        "BL_PC2_NAME=pc2\n"
        "BL_PC2_LABEL=SecondPC\n"
    )
    open(os.path.join(cfg, "machines", "pc2.env"), "w", encoding="utf-8", newline="\n").write(
        "BL_HOME=C:/work\nBL_JOBS=C:/work/jobs\n"
    )
    open(os.path.join(cfg, "machines", "server.env"), "w", encoding="utf-8", newline="\n").write(
        "BL_HOME=/srv/work\nBL_JOBS=/srv/jobs\n"
    )
    env = os.environ.copy()
    env.update(
        BL_ROOT=ROOT, BL_CONFIG=cfg, BL_PATHS_MACHINE="this-pc", BL_HOME=home, BL_OUT=out, BL_DATA=data,
        BL_REGISTER=reg, BL_QUEUE=qdir, BL_LANDQ=os.path.join(out, "land-queue.txt"),
        BL_BRANCH_PREFIX="feat", BL_GIT_REMOTE="origin", BL_FIX_BUILDER="agys",
        BL_SERVER="stub-server", BL_SERVER_JOBS="jobs", BL_SERVER_RUNS="~/jobs/runs",
        BL_SSH_KEY="/dev/null", BL_PC2="stub-pc2", BL_PC2_KEY="/dev/null",
        BL_PC2_NAME="pc2", BL_PC2_LABEL="SecondPC", BL_PC2_REVIEWS="C:/work/reviews",
        BL_JOB_MODEL_NEON_S="-Model gemini-4-neon-low -Advisor none",
        BL_JOB_MODEL_NEON_M="-Model gemini-4-neon-medium -Advisor none",
        JOB_HOST="", JOB_SIZE="S", JOB_SIZE_WHY="test",
    )
    return tmp, home, out, data, qdir, stub_bin, env


def test_6_idle_pc2_spillover():
    tmp, home, out, data, qdir, stub_bin, env = make_fixture()
    try:
        # agys has 1/1 slot full, opus has 1/1 full, pc2 has 1/2 full (holding C:/work/repo8)
        open(os.path.join(data, "jobs.tsv"), "w", encoding="utf-8", newline="\n").write(
            "2026-12-10 08:00\tserver\tagys\tbusy-srv\tA21\tfeat/busy\tb.md\trunning\n"
            "2026-12-10 08:00\tserver\topus\tbusy-opus\tA22\tfeat/opus\tb.md\trunning\n"
            "2026-12-10 08:00\tpc2\tpc2\tjobbusy-pc2\tA20\tC:/work/repo8\tb.md\trunning\n"
        )
        livef = os.path.join(qdir, ".livefiles")
        open(livef, "w", encoding="utf-8").write("agys-busy-srv src/clash.ts\n")

        b_opus = os.path.join(qdir, "01-opus-undo.md")
        open(b_opus, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=fix builder=opus name=opus-undo action=A23 size=S why="undo" touches=src/u.ts base=feat/u overlap=ok -->\n# Undo\n'
        )
        b_clash = os.path.join(qdir, "02-neon-clash.md")
        open(b_clash, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=feature builder=agys name=neon-clash action=A23 size=S why="clash" touches=src/clash.ts base=feat/trial-174 -->\n# Clash\n'
        )
        b_oldest = os.path.join(qdir, "03-neon-oldest.md")
        open(b_oldest, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=fix builder=agys name=neon-oldest action=A23 size=S why="fix1" touches=src/a.ts base=feat/a23 overlap=ok -->\n# Fix 1\n'
        )
        b_second = os.path.join(qdir, "04-neon-second.md")
        open(b_second, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=fix builder=agys name=neon-second action=A24 size=S why="fix2" touches=src/b.ts base=feat/a24 overlap=ok -->\n# Fix 2\n'
        )

        env6 = dict(env, MAX_AGYS="1", MAX_OPUS="1", MAX_PC2="2",
                    BL_PC2_BUILD_FOLDERS="C:/work/repo8 C:/work/repo9 C:/work/repo10")
        r = run([sys.executable, os.path.join(SCRIPTS, "autostart_plan.py"), qdir,
                 os.path.join(data, "jobs.tsv"), livef], env=env6)
        rows = [l.split("\x1f") for l in r.stdout.splitlines() if l.strip()]
        assert len(rows) == 1, f"expected exactly 1 spilled brief, got {rows}"
        path, b, name, act, base, wt, size, why, model, layer = rows[0]
        assert name == "neon-oldest" and b == "pc2" and wt == "C:/work/repo9" and model == "neon", rows[0]
        assert "moved neon-oldest" in r.stderr and "C:/work/repo9" in r.stderr, r.stderr

        # Check rewritten brief on disk
        txt = open(b_oldest, encoding="utf-8").read()
        lines = txt.splitlines()
        assert "builder=pc2" in lines[0] and "wt=C:/work/repo9" in lines[0] and "model=neon" in lines[0], lines[0]
        assert "SecondPC folder note: in C:/work/repo9" in lines[1], lines[1]
        assert "git checkout -f -B feat/neon-oldest origin/feat/a23" in lines[1], lines[1]

        # Opus and conflict-held and second (no free pc2 slot left) stayed untouched
        assert "builder=opus" in open(b_opus).readline()
        assert "builder=agys" in open(b_clash).readline()
        assert "builder=agys" in open(b_second).readline()

        # Also test agy (this PC) spillover when MAX_AGY=0 and PC2 has a free slot
        os.remove(b_oldest)
        os.remove(b_second)
        b_agy = os.path.join(qdir, "05-agy-wait.md")
        open(b_agy, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=fix builder=agy name=agy-wait action=A24 size=M why="agy" touches=src/c.ts base=feat/a24 overlap=ok -->\n# Agy\n'
        )
        env6b = dict(env6, MAX_AGY="0", MAX_PC2="2")
        r2 = run([sys.executable, os.path.join(SCRIPTS, "autostart_plan.py"), qdir,
                  os.path.join(data, "jobs.tsv"), livef], env=env6b)
        assert "agy-wait" in r2.stdout and "C:/work/repo9" in r2.stdout, r2.stdout
        print("test_6_idle_pc2_spillover: ok")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def test_7_unclaimed_and_gap_briefs():
    tmp, home, out, data, qdir, stub_bin, env = make_fixture()
    try:
        # A20 covered by queued brief; A21 by running job; A22 by active land-queue line; A23 has only # KEPT
        open(os.path.join(qdir, "01-a20.md"), "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=feature builder=agys name=a20-work action=A20 size=S why="w" touches=src/x.ts base=feat/trial-174 -->\n# A20\n'
        )
        open(os.path.join(data, "jobs.tsv"), "w", encoding="utf-8", newline="\n").write(
            "2026-12-10 08:00\tserver\tagys\ta21-run\tA21\tfeat/trial-174\tb.md\trunning\n"
        )
        open(os.path.join(out, "land-queue.txt"), "w", encoding="utf-8", newline="\n").write(
            "# TRAIN START\n"
            "A22 | feat/a22-ready 2222222 | ready\n"
            "# KEPT: A23 | feat/a23-old 2323232 | superseded\n"
        )

        # Before sync: A23 and A24 are unclaimed
        r_list = run([sys.executable, os.path.join(SCRIPTS, "find_work.py"), "list"], env=env)
        assert "2 unclaimed open action(s)" in r_list.stdout, r_list.stdout
        assert "A23\t" in r_list.stdout and "A24\t" in r_list.stdout, r_list.stdout

        # Sync writes Neon GAP brief for A24, leaves A23 alone
        r_sync = run([sys.executable, os.path.join(SCRIPTS, "find_work.py"), "sync"], env=env)
        assert "queued GAP brief a24-gap" in r_sync.stdout, r_sync.stdout
        gap_path = os.path.join(qdir, "10-a24-gap.md")
        assert os.path.isfile(gap_path), "10-a24-gap.md not written"
        gtxt = open(gap_path, encoding="utf-8").read()
        assert "builder=agys" in gtxt and "action=A24" in gtxt and "base=feat/trial-174" in gtxt, gtxt
        assert "gap-build=171" in gtxt and "L99-REPORT.md" in gtxt and "C:/work/reviews/L99-REPORT.md" in gtxt, gtxt

        # Second sync is idempotent
        r_sync2 = run([sys.executable, os.path.join(SCRIPTS, "find_work.py"), "sync"], env=env)
        assert "nothing new" in r_sync2.stdout, r_sync2.stdout

        # selfcheck.py reports unclaimed A23 (A24 now has a queued brief)
        r_sc = run([sys.executable, os.path.join(SCRIPTS, "selfcheck.py")], env=env)
        sc_lines = open(os.path.join(data, "selfcheck.txt"), encoding="utf-8").read().splitlines()
        uc_lines = [l for l in sc_lines if l.startswith("unclaimed:")]
        assert len(uc_lines) == 1 and "1 open action(s)" in uc_lines[0] and "A23" in uc_lines[0] and "A24" not in uc_lines[0], sc_lines

        # alerts.py picks up unclaimed finding on next change
        open(os.path.join(data, ".alerts-state.json"), "w", encoding="utf-8").write(
            json.dumps({"jobs": {}, "proofs": [], "selfcheck": [], "replan": "", "idle_streak": {}, "idle_alerted": {}})
        )
        run([sys.executable, os.path.join(SCRIPTS, "alerts.py"), "check"], env=env)
        al_txt = open(os.path.join(data, "alerts.txt"), encoding="utf-8").read()
        assert "selfcheck: unclaimed: 1 open action(s)" in al_txt and "A23" in al_txt, al_txt

        # Health tab renders "Open work nobody is on (1)" with A23
        r_tab = run([
            sys.executable, "-c",
            f"import sys; sys.path.insert(0, {SCRIPTS!r}); sys.path.insert(0, {PAGES!r}); "
            "import tabs, dashboard; am = tabs.load_actions_map(); "
            "D = {'actions': am.parse_register()[1], 'dropped': [], 'inb': {}}; "
            "F = {'_allpubs': [], 'why_err': '', 'unp': '', 'rep': '', 'nnowhy': 0, 'nowhy': ''}; "
            "res = tabs.health_tab(am, dashboard, D, F); print(res['html'])"
        ], env=env)
        assert "Open work nobody is on (1)" in r_tab.stdout and 'href="#A23"' in r_tab.stdout, r_tab.stdout
        print("test_7_unclaimed_and_gap_briefs: ok")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def test_8_live_wrong_base_stop():
    tmp, home, out, data, qdir, stub_bin, env = make_fixture()
    try:
        # Create a local git repo with feat/new so job.sh's base-existence check passes
        local_repo = os.path.join(tmp, "repo")
        run(["git", "init", local_repo])
        run(["git", "-C", local_repo, "config", "user.email", "t@example.com"])
        run(["git", "-C", local_repo, "config", "user.name", "Test"])
        open(os.path.join(local_repo, "a.txt"), "w").write("1\n")
        run(["git", "-C", local_repo, "add", "a.txt"])
        run(["git", "-C", local_repo, "commit", "-q", "-m", "init"])
        run(["git", "-C", local_repo, "branch", "-M", "feat/new"])

        ssh_log = os.path.join(tmp, "ssh.log")
        # Stub scp -> always ok
        scp_p = os.path.join(stub_bin, "scp")
        open(scp_p, "w", encoding="utf-8", newline="\n").write("#!/usr/bin/env bash\nexit 0\n")
        os.chmod(scp_p, os.stat(scp_p).st_mode | stat.S_IEXEC)

        # Stub ssh -> logs decoded commands; fails merge-base check with exit 2 for both server and PC2
        ssh_p = os.path.join(stub_bin, "ssh")
        open(ssh_p, "w", encoding="utf-8", newline="\n").write(
            f"#!{sys.executable}\n"
            "import base64, sys\n"
            f"log = open({ssh_log!r}, 'a', encoding='utf-8')\n"
            "cmd = ' '.join(sys.argv[1:])\n"
            "decoded = cmd\n"
            "if '-EncodedCommand ' in cmd:\n"
            "    b64 = cmd.split('-EncodedCommand ', 1)[1].strip().split()[0]\n"
            "    decoded = base64.b64decode(b64).decode('utf-16-le', errors='replace')\n"
            "log.write(decoded + '\\n---\\n')\n"
            "log.close()\n"
            "if 'git-upload-pack' in cmd:\n"
            "    sys.exit(0)\n"
            "if 'merge-base --is-ancestor' in decoded:\n"
            "    print('HEAD deadbee does not contain base feat/new (123456789)')\n"
            "    sys.exit(2)\n"
            "sys.exit(0)\n"
        )
        os.chmod(ssh_p, os.stat(ssh_p).st_mode | stat.S_IEXEC)

        # 8a: Server job on wrong base -> stopped via pkill, FAILED-TO-START, brief marked *.wrong-base.failed at once
        b_srv = os.path.join(qdir, "01-srv-bad.md")
        open(b_srv, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=fix builder=agys name=srv-bad action=A23 size=S why="srv" touches=src/a.ts base=feat/new overlap=ok -->\n# Srv\n'
        )
        # 8b: PC2 job on wrong base -> stopped via taskkill through remote/run.sh, FAILED-TO-START, brief marked *.wrong-base.failed at once
        b_pc2 = os.path.join(qdir, "02-pc2-bad.md")
        open(b_pc2, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=fix builder=pc2 name=pc2-bad action=A24 size=S why="pc2" touches=src/b.ts base=feat/new wt=C:/work/repo9 model=neon overlap=ok -->\n# Pc2\n'
        )

        # Also stub git ls-remote inside job.sh by using local_repo as BL_SERVER_GIT so ls-remote succeeds
        env8 = dict(env, BL_LOCAL_REPO=local_repo, BL_SERVER_GIT=local_repo.replace(os.sep, "/"),
                    MAX_AGYS="2", MAX_PC2="2")
        r = run_bash(stub_bin, os.path.join(SCRIPTS, "autostart.sh"), env=env8)

        log_txt = open(ssh_log, encoding="utf-8").read()
        assert "pkill -f 'agys-srv-bad'" in log_txt, f"server job was not stopped!\nstdout:\n{r.stdout}\nstderr:\n{r.stderr}\nssh:\n{log_txt}"
        assert "taskkill /T /F /PID" in log_txt and "^jobpc2-bad " in log_txt, f"PC2 job was not stopped!\n{log_txt}"

        assert not os.path.exists(b_srv) and os.path.isfile(b_srv + ".wrong-base.failed"), "server brief not marked wrong-base.failed"
        assert not os.path.exists(b_pc2) and os.path.isfile(b_pc2 + ".wrong-base.failed"), "PC2 brief not marked wrong-base.failed"

        tsv = open(os.path.join(data, "jobs.tsv"), encoding="utf-8").read()
        assert "srv-bad" in tsv and "jobpc2-bad" in tsv and tsv.count("FAILED-TO-START") == 2, tsv
        refusals = open(os.path.join(data, "start-refusals.tsv"), encoding="utf-8").read()
        assert "srv-bad\tfeat/new\t" in refusals and "jobpc2-bad\tfeat/new\t" in refusals, refusals
        print("test_8_live_wrong_base_stop: ok")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    test_6_idle_pc2_spillover()
    test_7_unclaimed_and_gap_briefs()
    test_8_live_wrong_base_stop()
