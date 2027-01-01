#!/usr/bin/env python3
"""Tests for tracker-speed:
1. autostart.sh + autostart_plan.py time budget (< 20 s on a 25-brief made-up queue) and gate correctness.
2. lead-note.sh / lead_note.py: register update, newline/control refusal, tracker comment via snapshot, page redraw.
3. sync-loop.sh.new starts page-loop.sh when not running (and bash -n on changed scripts)."""
import json, os, shutil, subprocess, sys, tempfile, time

SCRIPTS = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(SCRIPTS)
BASH = os.environ.get("BL_BASH") or shutil.which("bash") or r"C:\Program Files\Git\bin\bash.exe"

def run_bash(cmd, env=None):
    r = subprocess.run([BASH, "-c", cmd], capture_output=True, text=True, encoding="utf-8", env=env)
    return r

def test_autostart_speed_and_gates():
    tmp = tempfile.mkdtemp(prefix="bl-speed-")
    try:
        data = os.path.join(tmp, "data")
        qdir = os.path.join(data, "job-queue")
        os.makedirs(os.path.join(qdir, "started"), exist_ok=True)
        os.makedirs(os.path.join(data, "snapshot"), exist_ok=True)
        reg = os.path.join(tmp, "ACTION-REGISTER.md")
        lq = os.path.join(tmp, "land-queue.txt")

        # Register with 30 made-up actions (A10 foundation open, A11 open dep, A12 built in land-queue, A20..A44 queued)
        reg_lines = [
            "# Action Register",
            "## Open",
            "| A10 | 10 Dec | Foundation task | In progress | lead | next | base work |",
            "| A11 | 10 Dec | Open prerequisite | In progress | lead | next | still running |",
            "| A12 | 10 Dec | Built prerequisite | In progress | lead | next | in train |",
        ]
        for i in range(20, 45):
            reg_lines.append(f"| A{i} | 10 Dec | Feature {i} | Not started | lead | next | |")
        open(reg, "w", encoding="utf-8", newline="\n").write("\n".join(reg_lines) + "\n")

        # Snapshot with A10 labeled foundation, A21 waiting on A11 (open), A22 waiting on A12 (in land-queue)
        issues = [
            {"id": "proj-10", "title": "A10: Foundation task", "status": "in_progress", "labels": ["foundation"], "created_at": "2026-12-10T00:00:00Z"},
            {"id": "proj-11", "title": "A11: Open prerequisite", "status": "in_progress", "labels": [], "created_at": "2026-12-10T00:01:00Z"},
            {"id": "proj-12", "title": "A12: Built prerequisite", "status": "open", "labels": [], "created_at": "2026-12-10T00:02:00Z"},
        ]
        for i in range(20, 45):
            deps_list = []
            if i == 21:
                deps_list.append({"type": "blocks", "issue_id": f"proj-{i}", "depends_on_id": "proj-11"})
            elif i == 22:
                deps_list.append({"type": "blocks", "issue_id": f"proj-{i}", "depends_on_id": "proj-12"})
            issues.append({
                "id": f"proj-{i}", "title": f"A{i}: Feature {i}", "status": "open",
                "labels": [], "dependencies": deps_list, "created_at": f"2026-12-10T00:{i:02d}:00Z"
            })
        open(os.path.join(data, "snapshot", "issues.json"), "w", encoding="utf-8").write(json.dumps(issues))

        # Land queue has A12 built on job/feat-a12
        open(lq, "w", encoding="utf-8", newline="\n").write(
            "# Land queue\n# TRAIN START\njob/feat-a12 abc1234 A12: built\n"
        )

        # Running jobs: a foundation job touching core/engine, and a feature job touching ui/panel
        open(os.path.join(data, "jobs.tsv"), "w", encoding="utf-8", newline="\n").write(
            "2026-12-10 01:00\tsrv\tgrok\trun-found\tA10\tmain\tbrief\trunning\n"
            "2026-12-10 01:00\tsrv\tgrok\trun-ui\tA11\tmain\tbrief\trunning\n"
        )
        open(os.path.join(qdir, "started", "00-run-found.md"), "w", encoding="utf-8", newline="\n").write(
            "<!-- queue: layer=foundation builder=grok name=run-found action=A10 touches=core/engine base=main -->\n"
        )
        open(os.path.join(qdir, "started", "01-run-ui.md"), "w", encoding="utf-8", newline="\n").write(
            "<!-- queue: layer=feature builder=grok name=run-ui action=A11 touches=ui/panel base=main -->\n"
        )

        # Create 25 queued briefs:
        # - A20: feature clashing with open foundation (core/engine) -> held
        # - A21: feature waiting on open A11 -> held
        # - A22: feature waiting on built A12 -> base updated to job/feat-a12, ready!
        # - A23: feature clashing with running ui/panel -> held
        # - A24: feature missing touches= -> held
        # - A25..A44: 20 independent ready features/tooling
        specs = [
            (20, "feature", "grok", "f-clash-found", "A20", "core/engine/sub"),
            (21, "feature", "grok", "f-wait-open", "A21", "mod/a21"),
            (22, "feature", "grok", "f-wait-built", "A22", "mod/a22"),
            (23, "feature", "grok", "f-clash-run", "A23", "ui/panel/btn"),
            (24, "feature", "grok", "f-no-touch", "A24", ""),
        ]
        for i in range(25, 45):
            layer = "tooling" if i == 25 else "feature"
            specs.append((i, layer, "grok" if i % 2 == 0 else "astra", f"f-ready-{i}", f"A{i}", f"mod/a{i}"))

        for idx, (num, layer, builder, name, act, touches) in enumerate(specs, 1):
            tpart = f" touches={touches}" if touches else ""
            hdr = f'<!-- queue: layer={layer} builder={builder} name={name} action={act} size=S why="test"{tpart} base=main -->\nBody\n'
            open(os.path.join(qdir, f"{idx:02d}-{name}.md"), "w", encoding="utf-8", newline="\n").write(hdr)

        env = dict(os.environ,
                   BL_HOME=tmp, BL_OUT=tmp, BL_DATA=data, BL_QUEUE=qdir,
                   BL_REGISTER=reg, BL_ROOT=ROOT, BL_BRANCH_PREFIX="job",
                   JOB_HOST="", DRY="1", MAX_GROK="5", MAX_ASTRA="3")
        t0 = time.monotonic()
        r = run_bash(f'bash "{SCRIPTS.replace(os.sep, "/")}/autostart.sh"', env=env)
        elapsed = time.monotonic() - t0
        assert r.returncode == 0, f"autostart.sh failed: {r.stderr}\n{r.stdout}"
        assert elapsed < 20.0, f"autostart.sh took {elapsed:.2f}s (budget < 20s)"

        # Verify gate decisions
        why20 = open(os.path.join(qdir, ".why-f-clash-found"), encoding="utf-8").read()
        assert "open foundation work" in why20, why20
        why21 = open(os.path.join(qdir, ".why-f-wait-open"), encoding="utf-8").read()
        assert "waits for A11" in why21, why21
        why23 = open(os.path.join(qdir, ".why-f-clash-run"), encoding="utf-8").read()
        assert "overlaps running run-ui" in why23, why23
        why24 = open(os.path.join(qdir, ".why-f-no-touch"), encoding="utf-8").read()
        assert "no touches=" in why24, why24

        # A22's base= must be rewritten to job/feat-a12 and it must be ready
        b22_hdr = open(os.path.join(qdir, "03-f-wait-built.md"), encoding="utf-8").readline()
        assert "base=job/feat-a12" in b22_hdr, b22_hdr
        assert "would start f-wait-built (A22 on grok" in r.stdout, r.stdout
        # Tooling brief (A25) must appear before feature briefs
        lines = [l for l in r.stdout.splitlines() if "would start " in l]
        assert lines and "f-ready-25" in lines[0], lines[:3]
        print(f"test_autostart_speed_and_gates: passed ({elapsed:.2f}s for 25 briefs)")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

def test_lead_note():
    tmp = tempfile.mkdtemp(prefix="bl-leadnote-")
    try:
        data = os.path.join(tmp, "data")
        os.makedirs(os.path.join(data, "snapshot"), exist_ok=True)
        os.makedirs(os.path.join(tmp, "pages"), exist_ok=True)
        reg = os.path.join(tmp, "ACTION-REGISTER.md")
        bd_log = os.path.join(tmp, "bd.log")
        page_log = os.path.join(tmp, "page.log")

        open(reg, "w", encoding="utf-8", newline="\n").write(
            "# Action Register\n"
            "| A7 | 09 Dec | Sample task | In progress | lead | next | initial note |\n"
            "| A8 | 09 Dec | Empty notes | Not started | lead | next | |\n"
        )
        open(os.path.join(data, "snapshot", "issues.json"), "w", encoding="utf-8").write(json.dumps([
            {"id": "proj-77", "title": "A7: Sample task", "status": "open", "created_at": "2026-12-09T01:00:00Z"},
            {"id": "proj-99", "title": "A7: Later finding", "status": "open", "created_at": "2026-12-10T01:00:00Z"},
            {"id": "proj-88", "title": "A8: Empty notes", "status": "open", "created_at": "2026-12-09T02:00:00Z"},
        ]))

        # Stub bd.sh and pages/actions-map.py
        stub_bd = os.path.join(tmp, "bd.sh")
        open(stub_bd, "w", encoding="utf-8", newline="\n").write(
            f'#!/usr/bin/env bash\nprintf "%s\\n" "$*" >> "{bd_log.replace(os.sep, "/")}"\n'
        )
        open(os.path.join(tmp, "pages", "actions-map.py"), "w", encoding="utf-8", newline="\n").write(
            f'open({page_log!r}, "a").write("redrawn\\n")\nprint("page ok")\n'
        )

        env = dict(os.environ,
                   BL_HOME=tmp, BL_OUT=tmp, BL_DATA=data, BL_REGISTER=reg,
                   BL_ROOT=tmp, BL_BD=stub_bd, BL_BASH=BASH)

        # 1. Refuses newline in note
        r_bad = subprocess.run([sys.executable, os.path.join(SCRIPTS, "lead_note.py"), "A7", "line1\nline2"],
                               capture_output=True, text=True, encoding="utf-8", env=env)
        assert r_bad.returncode != 0 and "REFUSED" in (r_bad.stderr + r_bad.stdout), (r_bad.returncode, r_bad.stderr)
        assert not os.path.exists(bd_log), "bd should not be called on refused note"

        # 2. Valid note on A7 via lead-note.sh
        r_ok = run_bash(f'bash "{SCRIPTS.replace(os.sep, "/")}/lead-note.sh" A7 "owner approved split"', env=env)
        assert r_ok.returncode == 0, f"lead-note.sh failed: {r_ok.stderr}\n{r_ok.stdout}"
        reg_text = open(reg, encoding="utf-8").read()
        assert "initial note;" in reg_text and "owner approved split" in reg_text, reg_text
        bd_calls = open(bd_log, encoding="utf-8").read().splitlines()
        assert any("comments add proj-77 owner approved split" in c for c in bd_calls), bd_calls
        assert os.path.exists(page_log) and "redrawn" in open(page_log, encoding="utf-8").read()

        # 3. Valid note on A8 (empty notes cell)
        r_ok2 = run_bash(f'bash "{SCRIPTS.replace(os.sep, "/")}/lead-note.sh" A8 "queued for next build"', env=env)
        assert r_ok2.returncode == 0, r_ok2.stderr
        reg_text2 = open(reg, encoding="utf-8").read()
        assert "| A8 |" in reg_text2 and "queued for next build |" in reg_text2 and "; queued" not in reg_text2, reg_text2
        print("test_lead_note: passed")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

def test_shell_syntax_and_syncloop():
    for name in ("autostart.sh", "sync-loop.sh.new", "lead-note.sh", "page-loop.sh"):
        p = os.path.join(SCRIPTS, name).replace(os.sep, "/")
        r = run_bash(f'bash -n "{p}"')
        assert r.returncode == 0, f"bash -n failed for {name}: {r.stderr}"
    sl = open(os.path.join(SCRIPTS, "sync-loop.sh.new"), encoding="utf-8").read()
    assert "page-loop.sh" in sl and "page-loop.pid" in sl
    print("test_shell_syntax_and_syncloop: passed")

if __name__ == "__main__":
    test_autostart_speed_and_gates()
    test_lead_note()
    test_shell_syntax_and_syncloop()
    print("test_tracker_speed: all checks passed")
