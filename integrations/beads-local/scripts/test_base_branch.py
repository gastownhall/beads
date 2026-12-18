#!/usr/bin/env python3
"""Tests for base-branch push/refusal in job.sh + Health tab + autostart.sh retry logic."""
import os, sys, glob, stat, shutil, tempfile, subprocess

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


def make_env():
    tmp = tempfile.mkdtemp(prefix="bl_base_branch_")
    origin = os.path.join(tmp, "origin.git")
    server = os.path.join(tmp, "server.git")
    local = os.path.join(tmp, "local")
    data = os.path.join(tmp, "data")
    queue = os.path.join(data, "job-queue")
    stub_bin = os.path.join(tmp, "bin")
    os.makedirs(queue, exist_ok=True)
    os.makedirs(stub_bin, exist_ok=True)

    # Set up origin.git, server.git, and local repo with initial commit on main
    run(["git", "init", "--bare", origin])
    run(["git", "init", "--bare", server])
    run(["git", "init", local])
    git(local, "config", "user.email", "test@example.com")
    git(local, "config", "user.name", "Test")
    open(os.path.join(local, "README.md"), "w", encoding="utf-8").write("init\n")
    git(local, "add", "README.md")
    git(local, "commit", "-m", "init")
    git(local, "branch", "-M", "main")
    git(local, "remote", "add", "origin", origin)
    git(local, "push", "-q", "origin", "main")
    git(local, "push", "-q", server, "main")

    # Minimal register and config files
    reg = os.path.join(local, "ACTION-REGISTER.md")
    open(reg, "w", encoding="utf-8").write(
        "| A10 | Sample action | Open | - | - | build 1 (plan) | - |\n"
        "| A11 | Retry action | Open | - | - | build 1 (plan) | - |\n"
    )
    open(os.path.join(data, "jobs.tsv"), "w", encoding="utf-8").write("")
    open(os.path.join(data, "running.tsv"), "w", encoding="utf-8").write("host,kind,name\n")

    # Stub ssh and scp so job.sh launches without a real remote host
    for tool in ("ssh", "scp"):
        p = os.path.join(stub_bin, tool)
        open(p, "w", encoding="utf-8", newline="\n").write("#!/usr/bin/env bash\nexit 0\n")
        os.chmod(p, os.stat(p).st_mode | stat.S_IEXEC)

    # Paths file for paths.sh (isolated from real config)
    cfg = os.path.join(tmp, "cfg")
    os.makedirs(os.path.join(cfg, "machines"), exist_ok=True)
    open(os.path.join(cfg, "machines", "this-pc.env"), "w", encoding="utf-8", newline="\n").write(
        f"BL_HOME={local.replace(os.sep, '/')}\n"
        f"BL_OUT={tmp.replace(os.sep, '/')}\n"
        f"BL_DATA={data.replace(os.sep, '/')}\n"
        f"BL_REGISTER={reg.replace(os.sep, '/')}\n"
        f"BL_SERVER=stub-server\n"
        f"BL_SERVER_JOBS=jobs\n"
        f"BL_SSH_KEY=/dev/null\n"
        f"BL_PC2_NAME=pc2\n"
    )
    open(os.path.join(cfg, "machines", "pc2.env"), "w", encoding="utf-8", newline="\n").write("BL_JOBS=C:/jobs\n")

    env = os.environ.copy()
    env.update(
        BL_CONFIG=cfg,
        BL_PATHS_MACHINE="this-pc",
        BL_HOME=local,
        BL_OUT=tmp,
        BL_DATA=data,
        BL_REGISTER=reg,
        BL_QUEUE=queue,
        BL_SERVER="stub-server",
        BL_SERVER_GIT=server.replace(os.sep, "/"),
        BL_ORIGIN="origin",
        BL_SSH_KEY="/dev/null",
        BL_PC2_NAME="pc2",
        JOB_HOST="",
        JOB_SIZE="S",
        JOB_SIZE_WHY="test",
    )
    for k in list(env):
        if k.upper() == "PATH":
            env[k] = stub_bin + os.pathsep + env[k]
    return tmp, origin, server, local, data, queue, stub_bin, env


def main():
    tmp, origin, server, local, data, queue, stub_bin, env = make_env()
    try:
        brief = os.path.join(tmp, "b1.md")
        open(brief, "w", encoding="utf-8").write("Paths on this computer\nTest brief\n")

        # 1. Base branch on this PC only -> job.sh pushes it to server.git and starts
        git(local, "checkout", "-q", "-b", "feat/local-only")
        open(os.path.join(local, "a.txt"), "w", encoding="utf-8").write("a\n")
        git(local, "add", "a.txt")
        git(local, "commit", "-q", "-m", "local branch")
        git(local, "checkout", "-q", "main")

        r = run_bash(stub_bin, os.path.join(SCRIPTS, "job.sh"), "start", "grok", "j-local", "A10", "feat/local-only", brief, env=env)
        assert git(server, "rev-parse", "--verify", "refs/heads/feat/local-only"), "local branch was not pushed to server"

        # 2. Base branch on origin only (deleted locally) -> job.sh fetches from origin and pushes to server.git
        git(local, "checkout", "-q", "-b", "feat/origin-only")
        open(os.path.join(local, "b.txt"), "w", encoding="utf-8").write("b\n")
        git(local, "add", "b.txt")
        git(local, "commit", "-q", "-m", "origin branch")
        git(local, "push", "-q", "origin", "feat/origin-only")
        git(local, "checkout", "-q", "main")
        git(local, "branch", "-D", "feat/origin-only")
        git(local, "update-ref", "-d", "refs/remotes/origin/feat/origin-only")

        r = run_bash(stub_bin, os.path.join(SCRIPTS, "job.sh"), "start", "grok", "j-origin", "A10", "feat/origin-only", brief, env=env)
        assert git(server, "rev-parse", "--verify", "refs/heads/feat/origin-only"), "origin branch was not pushed to server"

        # 3. Base branch exists nowhere -> refused with reason, shown on Health tab (selfcheck.py)
        r = run_bash(stub_bin, os.path.join(SCRIPTS, "job.sh"), "start", "grok", "j-missing", "A10", "feat/nowhere", brief, env=env, check=False)
        assert r.returncode == 2, f"expected refusal rc=2, got {r.returncode}"
        assert "does not exist" in r.stderr, f"expected missing-base reason, got: {r.stderr}"
        refusals = open(os.path.join(data, "start-refusals.tsv"), encoding="utf-8").read()
        assert "j-missing\tfeat/nowhere\t" in refusals, f"refusal not recorded: {refusals}"

        # Check selfcheck.py surfaces it for the Health tab
        py = run([sys.executable, "-c", (
            f"import sys; sys.path.insert(0, {SCRIPTS!r}); import selfcheck; "
            "print('\\n'.join(selfcheck.checks()))"
        )], env=env)
        assert "start: j-missing:" in py.stdout, f"Health tab finding missing:\n{py.stdout}"

        # 4. Reused-name refusal: FAILED-TO-START allows retry; started still refuses
        with open(os.path.join(data, "jobs.tsv"), "a", encoding="utf-8") as h:
            h.write(f"2026-12-10 01:00\tserver\tgrok\tj-retry-ok\tA10\tmain\t{brief}\tFAILED-TO-START\n")
        r = run_bash(stub_bin, os.path.join(SCRIPTS, "job.sh"), "start", "grok", "j-retry-ok", "A10", "main", brief, env=env)
        r_dup = run_bash(stub_bin, os.path.join(SCRIPTS, "job.sh"), "start", "grok", "j-retry-ok", "A10", "main", brief, env=env, check=False)
        assert r_dup.returncode == 2 and "already used" in r_dup.stderr, f"expected already-used refusal, got: {r_dup.stderr}"

        # 5. autostart.sh: retry once cause is gone (attempt 1 fails, attempt 2 succeeds)
        q1 = os.path.join(queue, "01-retry-heal.md")
        open(q1, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=check builder=grok name=retry-heal action=A11 size=S why="test" touches=x base=feat/heal -->\n'
            "Paths on this computer\nRetry brief\n"
        )
        run_bash(stub_bin, os.path.join(SCRIPTS, "autostart.sh"), env=env)
        assert os.path.isfile(q1), "brief should remain in queue after 1st failed start"
        assert open(os.path.join(queue, ".retry-retry-heal"), encoding="utf-8").read().strip() == "1"

        # Now create feat/heal so the cause is gone; attempt 2 should succeed
        git(local, "branch", "feat/heal", "main")
        run_bash(stub_bin, os.path.join(SCRIPTS, "autostart.sh"), env=env)
        assert not os.path.exists(q1), "brief should have moved out of queue after retry succeeded"
        assert os.path.isfile(os.path.join(queue, "started", "01-retry-heal.md")), "brief should be in started/"
        assert not os.path.exists(os.path.join(queue, ".retry-retry-heal")), ".retry file should be cleaned up"

        # 6. autostart.sh: persistent failure -> retried up to 3 times, then .failed with reason side note
        q2 = os.path.join(queue, "02-retry-exhaust.md")
        open(q2, "w", encoding="utf-8", newline="\n").write(
            '<!-- queue: layer=check builder=grok name=retry-exhaust action=A11 size=S why="test" touches=y base=feat/never -->\n'
            "Paths on this computer\nExhaust brief\n"
        )
        run_bash(stub_bin, os.path.join(SCRIPTS, "autostart.sh"), env=env)
        assert os.path.isfile(q2), "should still be queued after attempt 1"
        run_bash(stub_bin, os.path.join(SCRIPTS, "autostart.sh"), env=env)
        assert os.path.isfile(q2), "should still be queued after attempt 2"
        run_bash(stub_bin, os.path.join(SCRIPTS, "autostart.sh"), env=env)
        assert not os.path.exists(q2), "should be moved to .failed after attempt 3"
        failed = glob.glob(os.path.join(queue, "02-retry-exhaust.md.*.failed"))
        assert len(failed) == 1, f"expected one .<reason>.failed file, got {failed}"
        assert "base-branch" in os.path.basename(failed[0]), f"expected reason in side note, got {failed[0]}"

        print("test_base_branch: all checks passed")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    main()
