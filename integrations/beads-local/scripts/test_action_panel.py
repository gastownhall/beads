#!/usr/bin/env python3
"""test_action_panel.py: unit tests for pages/action_panel.py (stage steps, work log, escaping, queue/index parsing)."""
import importlib.util, os, sys, tempfile
from datetime import datetime, timedelta

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(ROOT, "pages"))
sys.path.insert(0, os.path.join(ROOT, "scripts"))

import action_panel as P

# Minimal fake actions-map module so tests stay self-contained and never touch real project data.
class _FakeC:
    PC2 = "pc2"

class _FakeStageRule:
    import re as _re
    RULED = _re.compile(r"\bruled\b|\bspec\b|design note", _re.I)
    @staticmethod
    def branch_sha(text):
        import re
        m = re.search(r"\b(job/[\w./-]+)", text or "")
        if not m:
            return "", ""
        s = re.search(r"\b[0-9a-f]{7,40}\b", text[m.end():])
        return m.group(1), (s.group(0) if s else "")

class _FakeAM:
    C = _FakeC()
    stagerule = _FakeStageRule()
    STAGES = ["Asked", "Designed or ruled", "Building", "Built, waiting to merge", "In a published build"]
    AGENT = {"grok": "Grok", "astra": "Astra (Codex)", "opus": "Opus with Fable (server)", "agys": "Antigravity Neon", "pc2": "Opus on the second PC"}
    YEAR = 2026
    NOW = datetime(2026, 12, 10, 8, 0)
    DATA = ""
    BTB = {172: {"publish": datetime(2026, 12, 10, 7, 3)}}
    @staticmethod
    def esc(x):
        import html
        return html.escape(str(x), quote=True)
    @staticmethod
    def clean(s):
        return " ".join(str(s).split())
    @staticmethod
    def cut(s, n):
        s = " ".join(str(s).split())
        return s if len(s) <= n else s[:n - 3] + "..."
    @staticmethod
    def rich(s):
        return _FakeAM.esc(str(s).replace("**", ""))
    @staticmethod
    def read(path):
        try:
            return open(path, encoding="utf-8").read()
        except OSError:
            return ""
    @staticmethod
    def tf(d, full=False):
        return f"{d.day} {d:%b %H:%M}"
    @staticmethod
    def dur(sec):
        m = int(round(sec / 60))
        if m < 90:
            return f"{m} min"
        return f"{m // 60} h {m % 60:02d} min" if m % 60 else f"{m // 60} h"


with tempfile.TemporaryDirectory() as tmp:
    _FakeAM.DATA = tmp
    col = os.path.join(tmp, "collected")
    os.makedirs(col)
    qdir = os.path.join(tmp, "job-queue")
    os.makedirs(qdir)

    # 1. collected/index.tsv with wrapped continuation line
    with open(os.path.join(col, "index.tsv"), "w", encoding="utf-8") as f:
        f.write(
            "2026-12-10 03:20\tagys-a88-why\texit 0\tserver/agys-a88-why@9eef1b425\tyes\n"
            "2026-12-10 03:40\tgrok-rv-agys-a88-why\texit 0\tserver/grok-rv-agys-a88-why@9eef1b425\tyes\n"
            "2026-12-10 04:05\tpc2-window-a88\texit 0 2026-12-10T04:05:10\tpc2/job/a88-check@abcdef123\n"
            "\tyes\n"
        )
    idx = P.load_collected_index(tmp)
    assert "agys-a88-why" in idx and idx["agys-a88-why"]["t"] == datetime(2026, 12, 10, 3, 20), idx
    assert "pc2-window-a88" in idx and idx["pc2-window-a88"]["pushed"] == "yes", idx

    # 2. Reports: builder (partly done + XSS), review (3 MEDIUM), window check (WORKS)
    os.makedirs(os.path.join(col, "agys-a88-why"))
    with open(os.path.join(col, "agys-a88-why", "agys-a88-why.md"), "w", encoding="utf-8") as f:
        f.write("1. **RESULT**: partly done — added helper <script>alert(1)</script> for disabled controls.\n")
    os.makedirs(os.path.join(col, "grok-rv-agys-a88-why"))
    with open(os.path.join(col, "grok-rv-agys-a88-why", "grok-rv-agys-a88-why.md"), "w", encoding="utf-8") as f:
        f.write("Review of job/agys-a88-why.\n\nThree medium findings.\n## 1. Medium — hover clears title\n## 2. Medium — chooser\n## 3. Medium — undo\n")
    os.makedirs(os.path.join(col, "pc2-window-a88"))
    with open(os.path.join(col, "pc2-window-a88", "pc2-window-a88.md"), "w", encoding="utf-8") as f:
        f.write("RESULT: WORKS — verified disabled tooltips in window.\n")

    # 3. Queue brief
    with open(os.path.join(qdir, "05-next-step.md"), "w", encoding="utf-8") as f:
        f.write("<!-- queue: builder=astra name=a99-fix action=A99 size=S -->\n# A99\n")
    qinfo = P.parse_queue(qdir, lambda s: set(s.split("/")))
    assert qinfo == {"A99": {"builder": "astra", "name": "a99-fix"}}, qinfo

    # 4. Machine & agent labels (never expose IP/user@host)
    assert P.machine_label("this-pc", "pc2", "Second PC") == "this PC"
    assert P.machine_label("server", "pc2", "Second PC") == "the server"
    assert P.machine_label("pc2", "pc2", "Second PC") == "Second PC"
    assert P.machine_label("user@10.0.0.5", "pc2", "Second PC") == "worker"
    assert P.agent_label("agys", "a88-why", _FakeAM.AGENT) == "Antigravity Neon"

    # 5. Entails HTML: running job, finished builder (2 h 05 min), parallel review (3 MEDIUM), window check (WORKS), lead note, escaped HTML
    j_build = dict(started="2026-12-10 01:15", machine="server", kind="agys", name="a88-why", action="A88", base="job/trial-172", brief="", state="ended", live_name="", running=False, actions={"A88"})
    j_rev = dict(started="2026-12-10 03:25", machine="server", kind="grok", name="rv-agys-a88-why", action="A142", base="job/agys-a88-why", brief="", state="ended", live_name="", running=False, actions={"A142"})
    j_win = dict(started="2026-12-10 03:50", machine="pc2", kind="pc2", name="window-a88", action="A88", base="job/agys-a88-why", brief="", state="ended", live_name="", running=False, actions={"A88"})
    j_live = dict(started="2026-12-10 07:25", machine="server", kind="opus", name="a88-followup", action="A88", base="job/trial-172", brief="", state="running", live_name="opus-a88-followup", running=True, actions={"A88"})
    all_jobs = [j_build, j_rev, j_win, j_live]
    a88 = dict(id="A88", kind="open", stage=3, asked="22 Nov", owner="Antigravity Neon", status="In progress",
               entries=[("10 Dec 02:05", "lead: ruled to keep one helper")],
               jobs=[j_build, j_win, j_live], sched=[], land=[], landed=[], decisions=[],
               builds=[174], group=174, flag="", partly=[], pending=[])
    track_issue = dict(comments=[
        dict(author="tracker-stage", text="stage: building, ...", created_at="2026-12-10T02:00:00Z"),
        dict(author="lead", text="Checked the report <b>ok</b>", created_at="2026-12-10T01:00:00Z"),
    ])
    html_ent = P.entails_html(_FakeAM, a88, all_jobs, idx, track_issue)
    assert "running for 35 min" in html_ent, html_ent
    assert "2 h 05 min" in html_ent, html_ent
    assert "partly done" in html_ent, html_ent
    assert "review: 3 MEDIUM" in html_ent, html_ent
    assert "window check: WORKS" in html_ent, html_ent
    assert "9eef1b42" in html_ent, html_ent
    assert "&lt;script&gt;alert(1)&lt;/script&gt;" in html_ent and "<script>" not in html_ent, html_ent
    assert "<b>lead</b>" in html_ent and "10 Dec 02:05" in html_ent, html_ent
    # Running job comes before finished jobs (newest first)
    assert html_ent.index("running for 35 min") < html_ent.index("window check: WORKS") < html_ent.index("review: 3 MEDIUM") < html_ent.index("2 h 05 min"), html_ent

    # 6. Stage steps HTML: reached vs planned vs not planned yet
    TL = {174: {"expected": datetime(2026, 12, 11, 14, 0)}}
    st_html = P.stage_steps_html(_FakeAM, a88, all_jobs, idx, qinfo, TL)
    assert "Asked:</b> owner, 22 Nov" in st_html, st_html
    assert "Designed or ruled:</b> lead, 10 Dec 02:05" in st_html, st_html
    assert "Opus with Fable (server)" in st_html and "on the server" not in st_html and "running for 35 min" in st_html, st_html
    assert "planned: build 174, expected about 11 Dec 14:00" in st_html, st_html

    # Action with queued brief and no target build -> shows queued brief and "not planned yet"
    a99 = dict(id="A99", kind="open", stage=1, asked="10 Dec", owner="", status="Not started",
               entries=[], jobs=[], sched=[], land=[], landed=[], decisions=[],
               builds=[], group="none", flag="", partly=[], pending=[])
    st99 = P.stage_steps_html(_FakeAM, a99, [], idx, qinfo, TL)
    assert "Designed or ruled:</b> not planned yet" in st99, st99
    assert "Building:</b> planned: Astra (Codex), brief a99-fix" in st99, st99
    assert "In a published build:</b> not planned yet" in st99, st99

    # Done action -> shows published build and time
    a10 = dict(id="A10", kind="done", stage=5, asked="1 Dec", owner="Grok", status="Done in build 172",
               done_build=172, entries=[], jobs=[], sched=[], land=[], landed=[], decisions=[],
               builds=[], group="none", flag="", partly=[], pending=[])
    st10 = P.stage_steps_html(_FakeAM, a10, [], idx, qinfo, TL)
    assert "In a published build:</b> build 172, 10 Dec 07:03" in st10, st10

print("test_action_panel: all checks passed")
