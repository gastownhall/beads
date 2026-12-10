#!/usr/bin/env python3
"""action_panel.py: detail-panel blocks for pages/actions-map.py.

Builds two blocks for each action's slide-out panel:
  1. Stage steps under the five-stage bar: who did each reached step and when; what is planned for unreached steps
     ("not planned yet" when nothing is known, never a guess).
  2. "What it entails": one entry per piece of work, newest first (jobs from jobs.tsv + running.tsv + collected/index.tsv
     + collected reports, tracker comments on the action's own issue, and the register's dated notes).

Pure local files only: no ssh, no tracker calls, no hardcoded project/machine names.
"""
import glob, os, re
from datetime import datetime

NUM_WORDS = {"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10}
_SKIP_AUTHORS = {"tracker-stage", "tracker-size"}


def _pdt(s):
    try:
        return datetime.strptime((s or "").strip()[:16], "%Y-%m-%d %H:%M")
    except ValueError:
        return None


def _utc_local(s):
    try:
        d = datetime.strptime((s or "")[:19], "%Y-%m-%dT%H:%M:%S")
        return d + (datetime.now() - datetime.utcnow())
    except ValueError:
        return None


def load_collected_index(data_dir):
    """Read collected/index.tsv -> {job_name: dict(t, job, exit, branch, pushed)}.
    Joins wrapped continuation lines so an embedded newline in an exit field does not drop the row."""
    path = os.path.join(data_dir, "collected", "index.tsv")
    try:
        raw = open(path, encoding="utf-8", errors="replace").read().replace("\r\n", "\n").replace("\r", "\n")
    except OSError:
        return {}
    lines = []
    for l in raw.split("\n"):
        if not l.strip():
            continue
        if re.match(r"^\d{4}-\d{2}-\d{2}\s", l):
            lines.append(l)
        elif lines:
            lines[-1] += l
    out = {}
    for l in lines:
        c = l.split("\t")
        if len(c) >= 5 and c[1].strip():
            job = c[1].strip()
            out[job] = dict(t=_pdt(c[0]), job=job, exit=c[2].strip(), branch=c[3].strip(), pushed=c[4].strip())
    return out


def parse_queue(queue_dir, action_ids_fn):
    """Read queued briefs (*.md) -> {action_id: dict(builder, name)} (first brief per action wins)."""
    out = {}
    try:
        for f in sorted(glob.glob(os.path.join(queue_dir, "*.md"))):
            first = open(f, encoding="utf-8", errors="replace").readline()
            ma = re.search(r"\baction=([^\s>]+)", first)
            if not ma:
                continue
            mb = re.search(r"\bbuilder=([^\s>]+)", first)
            mn = re.search(r"\bname=([^\s>]+)", first)
            name = mn.group(1) if mn else os.path.splitext(os.path.basename(f))[0]
            builder = mb.group(1) if mb else ""
            for aid in action_ids_fn(ma.group(1)):
                out.setdefault(aid, dict(builder=builder, name=name))
    except OSError:
        pass
    return out


def machine_label(machine, pc2_name, pc2_label=""):
    """Plain computer name from config, never an IP or user@host address."""
    m = (machine or "").strip()
    if not m:
        return ""
    if m == "this-pc":
        return "this PC"
    if m == "server":
        return "the server"
    if pc2_name and m == pc2_name:
        return pc2_label or "the second PC"
    if "@" in m or re.search(r"\d+\.\d+\.\d+\.\d+", m):
        return "worker"
    return m


def agent_label(kind, job_name, agent_map):
    """Plain agent name from BL_AGENT_NAMES."""
    k = (kind or "").strip()
    if k in agent_map:
        return agent_map[k]
    jn = (job_name or "").strip()
    if "-" in jn:
        pre = jn.split("-", 1)[0]
        if pre in agent_map:
            return agent_map[pre]
    if k == "not from job.sh" or not k:
        return "Manual job"
    return k


def _lookup_idx(job, col_idx):
    for key in (f"{job.get('kind', '')}-{job.get('name', '')}", job.get("name", ""), job.get("live_name", "")):
        if key and key in col_idx:
            return col_idx[key]
    return None


def _find_report_path(data_dir, job, idx_rec):
    cands = []
    if idx_rec and idx_rec.get("job"):
        cands.append(idx_rec["job"])
    full = f"{job.get('kind', '')}-{job.get('name', '')}"
    for c in (full, job.get("name", "")):
        if c and c not in cands:
            cands.append(c)
    for dname in cands:
        d = os.path.join(data_dir, "collected", dname)
        if not os.path.isdir(d):
            continue
        for fname in (f"{dname}.md", "report.md", "report.txt"):
            p = os.path.join(d, fname)
            if os.path.isfile(p):
                return p
        mds = sorted(glob.glob(os.path.join(d, "*.md")))
        if mds:
            return mds[0]
        logs = sorted(glob.glob(os.path.join(d, "*.log")))
        if logs:
            return logs[0]
    return ""


def _split_branch_sha(raw, pc2_name):
    s = (raw or "").strip()
    if not s:
        return "", ""
    br, sha = (s.split("@", 1) + [""])[:2]
    br = br.strip().rstrip(".")
    sha = sha.strip()[:8]
    for pref in ("server/", f"{pc2_name}/"):
        if br.startswith(pref) and "/" in br[len(pref):]:
            br = br[len(pref):]
    return br, sha


def _review_verdict(text):
    """Extract 'clean' or HIGH/MEDIUM finding counts from a review report."""
    if not text:
        return ""
    if re.search(r"(?im)^\s*(?:verdict\s*[:—-]\s*)?(?:clean|no findings|0\s+high\s*,\s*0\s+medium)\b", text):
        return "review: clean"
    hi = len(re.findall(r"(?im)^#+\s*(?:\d+\.\s*)?high\b", text))
    med = len(re.findall(r"(?im)^#+\s*(?:\d+\.\s*)?medium\b", text))
    if not hi and not med:
        m = re.search(r"(?i)\b(\d+|one|two|three|four|five|six|seven|eight|nine|ten)\s+high\b", text)
        if m:
            hi = int(m.group(1)) if m.group(1).isdigit() else NUM_WORDS.get(m.group(1).lower(), 0)
        m = re.search(r"(?i)\b(\d+|one|two|three|four|five|six|seven|eight|nine|ten)\s+medium\b", text)
        if m:
            med = int(m.group(1)) if m.group(1).isdigit() else NUM_WORDS.get(m.group(1).lower(), 0)
    parts = []
    if hi:
        parts.append(f"{hi} HIGH")
    if med:
        parts.append(f"{med} MEDIUM")
    if parts:
        return "review: " + ", ".join(parts)
    return ""


def _window_verdict(text):
    if not text:
        return ""
    for line in text.splitlines():
        if re.search(r"\b(RESULT|VERDICT)\b", line, re.I):
            m = re.search(r"\b(WORKS|GAP)\b", line)
            if m:
                return f"window check: {m.group(1)}"
    m = re.search(r"(?m)^\s*(WORKS|GAP)\b", text)
    return f"window check: {m.group(1)}" if m else ""


def parse_report(am, data_dir, job, idx_rec, job_comments):
    """Return dict(outcome, result, verdict, branch, sha, end_dt) for a job."""
    rpath = _find_report_path(data_dir, job, idx_rec)
    text = am.read(rpath) if rpath else ""
    result = ""
    for m in re.finditer(r"(?im)^\s*(?:\d+\.\s*)?\*{0,2}RESULT\*{0,2}\s*[:—-]\s*(.+)$", text):
        result = am.clean(m.group(1).replace("**", ""))
        break
    is_review = (job.get("kind") == "grok" or (job.get("name") or "").startswith(("rv-", "review-"))
                 or bool(re.search(r"\breview of\b", text[:600], re.I)))
    is_check = bool(re.search(r"\b(window|check|verdict)\b", job.get("name") or "", re.I))
    verdict = _review_verdict(text) if is_review else (_window_verdict(text) if is_check else "")
    if not verdict and not is_review and text and re.search(r"\b(WORKS|GAP)\b", result):
        verdict = _window_verdict(result)

    br, sha = _split_branch_sha(idx_rec["branch"] if idx_rec else "", am.C.PC2)
    if not br and text:
        br, sha = am.stagerule.branch_sha(text)
        sha = sha[:8]
    if not br:
        for c in job_comments:
            b2, s2 = am.stagerule.branch_sha(c.get("text") or "")
            if b2:
                br, sha = b2, s2[:8]
                break

    if not result and job_comments:
        for c in reversed(job_comments):
            ct = am.clean(c.get("text") or "")
            if ct and not re.match(r"^job \S+ ended exit \d+", ct, re.I) and "started work on this" not in ct:
                result = ct
                break

    if job.get("running"):
        outcome = "running"
    else:
        rl = result.lower()
        ex = (idx_rec.get("exit") or "").lower() if idx_rec else ""
        st = (job.get("state") or "").lower()
        if re.match(r"part(?:ly|ial)\b", rl):
            outcome = "partly done"
        elif re.match(r"done\b", rl):
            outcome = "done"
        elif re.match(r"fail", rl):
            outcome = "failed"
        elif re.match(r"(?:stopped|blocked)\b", rl):
            outcome = "stopped"
        elif ex.startswith("exit 0"):
            outcome = "done"
        elif ex.startswith("exit ") or st in ("failed", "refused"):
            outcome = "failed"
        elif st == "ended":
            outcome = "stopped"
        else:
            outcome = st or "stopped"

    end_dt = idx_rec["t"] if idx_rec and idx_rec.get("t") else None
    if not end_dt and not job.get("running") and rpath:
        try:
            mt = datetime.fromtimestamp(os.path.getmtime(rpath))
            st_dt = _pdt(job.get("started"))
            if not st_dt or mt >= st_dt:
                end_dt = mt
        except OSError:
            pass
    return dict(outcome=outcome, result=am.cut(result, 240) if result else "", verdict=verdict,
                branch=br, sha=sha, end_dt=end_dt)


def related_jobs(a, all_jobs):
    """Action's own jobs plus parallel review/test jobs targeting one of those jobs."""
    base_jobs = list(a.get("jobs") or [])
    keys = set()
    for j in base_jobs:
        if len(j.get("name") or "") >= 4:
            keys.add(j["name"])
            keys.add(f"{j.get('kind', '')}-{j['name']}")
    seen = {(j.get("started"), j.get("machine"), j.get("name")) for j in base_jobs}
    out = list(base_jobs)
    for r in all_jobs:
        sig = (r.get("started"), r.get("machine"), r.get("name"))
        if sig in seen:
            continue
        rn = r.get("name") or ""
        rb = r.get("base") or ""
        hit = any(rn in (f"rv-{k}", f"ts-{k}", f"jobts-{k}") or rb.endswith("/" + k) for k in keys)
        if hit:
            seen.add(sig)
            out.append(r)
    return out


def _who_where(agent, comp):
    if not comp:
        return agent
    low = agent.lower()
    core = comp.lower().removeprefix("the ").strip()
    if core and core in low:
        return agent
    return f"{agent} on {comp}"
def _fmt_span(am, start_dt, end_dt, running):
    if running:
        if start_dt and am.NOW >= start_dt:
            el = am.dur((am.NOW - start_dt).total_seconds())
            return f"started {am.tf(start_dt, True)}, running for {el}"
        return "running now"
    if start_dt and end_dt and end_dt >= start_dt:
        same_day = start_dt.date() == end_dt.date()
        end_s = f"{end_dt:%H:%M}" if same_day else am.tf(end_dt, True)
        return f"{am.tf(start_dt, True)} – {end_s} ({am.dur((end_dt - start_dt).total_seconds())})"
    if start_dt:
        return f"started {am.tf(start_dt, True)}"
    if end_dt:
        return f"ended {am.tf(end_dt, True)}"
    return ""


def entails_html(am, a, all_jobs, col_idx, track_issue):
    """Render the 'What it entails' unified work log, newest first."""
    pc2_label = os.environ.get("BL_PC2_LABEL") or "the second PC"
    jobs = related_jobs(a, all_jobs)
    comments = (track_issue or {}).get("comments") or []
    job_id_set = set()
    for j in jobs:
        job_id_set.add(j.get("name") or "")
        job_id_set.add(f"{j.get('kind', '')}-{j.get('name', '')}")

    items = []
    for j in jobs:
        jnames = {j.get("name") or "", f"{j.get('kind', '')}-{j.get('name', '')}"}
        jc = [c for c in comments if (c.get("author") or "") in jnames]
        idx_rec = _lookup_idx(j, col_idx)
        info = parse_report(am, am.DATA, j, idx_rec, jc)
        start_dt = _pdt(j.get("started"))
        agent = agent_label(j.get("kind"), j.get("name"), am.AGENT)
        comp = machine_label(j.get("machine"), am.C.PC2, pc2_label)
        span = _fmt_span(am, start_dt, info["end_dt"], j.get("running"))
        ww = _who_where(agent, comp)
        head = [f'<b>{am.esc(agent)}</b>' + (f' on {am.esc(comp)}' if ww != agent else '')]
        if span:
            head.append(f'· <span class="wtime">{am.esc(span)}</span>')
        tags = []
        cls = "ok" if info["outcome"] == "done" else ("live" if info["outcome"] == "running" else ("bad" if info["outcome"] == "failed" else "warn"))
        tags.append(f'<span class="wout w-{cls}">{am.esc(info["outcome"])}</span>')
        if info["verdict"]:
            vcls = "ok" if ("clean" in info["verdict"] or "WORKS" in info["verdict"]) else "warn"
            tags.append(f'<span class="wout w-{vcls}">{am.esc(info["verdict"])}</span>')
        if info["branch"]:
            btxt = info["branch"] + (f" {info['sha']}" if info["sha"] else "")
            tags.append(f'<code>{am.esc(btxt)}</code>')
        line2 = " ".join(tags)
        body = f'<div class="wres">{am.esc(info["result"])}</div>' if info["result"] else ""
        sort_dt = am.NOW if j.get("running") else (info["end_dt"] or start_dt or datetime.min)
        items.append((1 if j.get("running") else 0, sort_dt,
                      f'<li class="wi"><div class="wh">{" ".join(head)}</div><div class="wm">{line2}</div>{body}</li>'))

    for c in comments:
        author = (c.get("author") or "").strip()
        text = am.clean(c.get("text") or "")
        if not text or author in _SKIP_AUTHORS:
            continue
        if author in job_id_set and (re.match(r"^(?:job \S+ ended|branch \S+ commit)", text, re.I) or "started work on this" in text):
            continue
        dt = _utc_local(c.get("created_at") or "")
        who = am.AGENT.get(author, author) if author else "tracker"
        when = am.tf(dt, True) if dt else ""
        items.append((0, dt or datetime.min,
                      f'<li class="wi"><div class="wh"><b>{am.esc(who)}</b>'
                      + (f' · <span class="wtime">{am.esc(when)}</span>' if when else "")
                      + f'</div><div class="wres">{am.esc(am.cut(text, 320))}</div></li>'))

    for lab, seg in a.get("entries") or []:
        if lab:
            try:
                dt = datetime.strptime(f"{am.YEAR} {lab}", "%Y %d %b %H:%M")
            except ValueError:
                dt = datetime.min
            who = "owner" if re.match(r"^owner\s*:", seg, re.I) else "lead"
            body = re.sub(r"^lead\s*:\s*", "", seg, flags=re.I) if who == "lead" else seg
            items.append((0, dt,
                          f'<li class="wi"><div class="wh"><b>{am.esc(who)}</b> · <span class="wtime">{am.esc(lab)}</span></div>'
                          f'<div class="wres">{am.rich(body) or "<span class=muted>(no text)</span>"}</div></li>'))
        elif seg:
            items.append((-1, datetime.min,
                          f'<li class="wi"><div class="wh"><b>lead</b> · <span class="wtime">Initial note</span></div>'
                          f'<div class="wres">{am.rich(seg)}</div></li>'))

    if not items:
        return '<p class="muted">No work or notes recorded yet.</p>'
    items.sort(key=lambda x: (x[0], x[1]), reverse=True)
    return '<ul class="ent work-log">' + "".join(x[2] for x in items) + "</ul>"


def _latest_build_job(jobs):
    if not jobs:
        return None
    live = [j for j in jobs if j.get("running")]
    if live:
        return max(live, key=lambda j: j.get("started") or "")
    non_rv = [j for j in jobs if j.get("kind") != "grok" and not (j.get("name") or "").startswith(("rv-", "ts-", "jobts-"))]
    pool = non_rv or jobs
    return max(pool, key=lambda j: j.get("started") or "")


def stage_steps_html(am, a, all_jobs, col_idx, queued_info, TL):
    """Render the five stage steps under the panel's stage bar: who & when if reached, what is planned if not."""
    st = a["stage"]
    pc2_label = os.environ.get("BL_PC2_LABEL") or "the second PC"
    jobs = related_jobs(a, all_jobs)
    bj = _latest_build_job(jobs)
    qinfo = queued_info.get(a["id"])
    tgt_builds = a.get("builds") or []
    tgt_b = min(tgt_builds) if tgt_builds else None
    tgt_exp = (TL.get(tgt_b) or {}).get("expected") if tgt_b else None

    def plan_build_txt():
        if tgt_b:
            return f"planned: build {tgt_b}" + (f", expected about {am.tf(tgt_exp, True)}" if tgt_exp else "")
        if a.get("group") == "standing":
            return "standing rule or tooling (no build)"
        if a.get("group") == "future":
            return "planned: future pool (no build assigned yet)"
        return "not planned yet"

    # 1. Asked
    asked_who = "owner" + (f", {a['asked']}" if a.get("asked") else "")
    s1 = ("reached", asked_who)

    # 2. Designed or ruled
    if st >= 2 or a["kind"] == "done":
        d_when = ""
        for lab, seg in a.get("entries") or []:
            if lab and am.stagerule.RULED.search(seg):
                d_when = lab
                break
        if a.get("decisions"):
            d0 = a["decisions"][0]
            s2_txt = f"lead ({d0['id']}" + (f", {d0['date']}" if d0.get("date") else "") + ")"
        elif d_when:
            s2_txt = f"lead, {d_when}"
        elif any(r.get("ruling") for r in a.get("sched") or []):
            s2_txt = "lead (schedule ruling)"
        else:
            s2_txt = "lead"
        s2 = ("reached", s2_txt)
    else:
        if a.get("flag") == "waiting":
            s2 = ("pending", "waiting on the owner")
        else:
            s2 = ("pending", "not planned yet")

    # 3. Building
    if st >= 3 or bj:
        if bj:
            ag = agent_label(bj.get("kind"), bj.get("name"), am.AGENT)
            cm = machine_label(bj.get("machine"), am.C.PC2, pc2_label)
            st_dt = _pdt(bj.get("started"))
            where = _who_where(ag, cm)
            if bj.get("running"):
                el = am.dur((am.NOW - st_dt).total_seconds()) if st_dt and am.NOW >= st_dt else ""
                s3_txt = f"{where}, since {am.tf(st_dt, True)}" + (f" (running for {el})" if el else "")
                s3 = ("active", s3_txt)
            else:
                s3_txt = f"{where}, {am.tf(st_dt, True)}" if st_dt else where
                s3 = ("reached", s3_txt)
        elif a.get("owner"):
            s3 = ("reached", a["owner"])
        else:
            s3 = ("reached", "recorded in register")
    else:
        if qinfo:
            qb = agent_label(qinfo["builder"], qinfo["name"], am.AGENT) if qinfo.get("builder") else "queued"
            s3 = ("pending", f"planned: {qb}, brief {qinfo['name']}")
        elif a.get("sched") and a["sched"][0].get("builder"):
            s3 = ("pending", f"planned: {a['sched'][0]['builder']}")
        else:
            s3 = ("pending", "not planned yet")

    # 4. Built, waiting to merge
    if st >= 4:
        if a.get("land"):
            br, sha = am.stagerule.branch_sha(a["land"][-1]["text"])
            idx_rec = _lookup_idx(bj, col_idx) if bj else None
            end_dt = idx_rec["t"] if idx_rec and idx_rec.get("t") else None
            ag = agent_label(bj.get("kind"), bj.get("name"), am.AGENT) if bj else ""
            bits = []
            if ag:
                bits.append(ag)
            if end_dt:
                bits.append(am.tf(end_dt, True))
            if br:
                bits.append(f"branch {br}" + (f" {sha[:8]}" if sha else ""))
            s4 = ("reached", ", ".join(bits) if bits else "in land queue")
        elif a.get("landed"):
            m = a["landed"][-1].get("merged")
            s4 = ("reached", f"merged for build {m}" if m else "merged")
        elif a["kind"] == "done" and a.get("done_build"):
            s4 = ("reached", f"merged for build {a['done_build']}")
        else:
            s4 = ("reached", "ready to merge")
    else:
        if tgt_b:
            s4 = ("pending", plan_build_txt())
        elif qinfo:
            s4 = ("pending", f"planned after brief {qinfo['name']}")
        else:
            s4 = ("pending", "not planned yet")

    # 5. In a published build
    if a["kind"] == "done":
        db = a.get("done_build")
        p = (am.BTB.get(db) or {}).get("publish") if db else None
        if db and p:
            s5 = ("reached", f"build {db}, {am.tf(p, True)}")
        elif db:
            s5 = ("reached", f"build {db}")
        else:
            s5 = ("reached", "published (build not stated)")
    elif a.get("pending"):
        pb = max(a["pending"])
        p = (am.BTB.get(pb) or {}).get("publish")
        s5 = ("active", f"build {pb}" + (f", {am.tf(p, True)}" if p else "") + " (verdict pending)")
    else:
        txt = plan_build_txt()
        if a.get("partly"):
            txt += f" (partly in build {', '.join(map(str, a['partly']))})"
        s5 = ("pending", txt)

    steps = list(zip(am.STAGES, [s1, s2, s3, s4, s5]))
    lis = "".join(f'<li class="st-{cls}"><b>{am.esc(name)}:</b> {am.esc(txt)}</li>' for name, (cls, txt) in steps)
    return f'<ol class="ssteps">{lis}</ol>'
