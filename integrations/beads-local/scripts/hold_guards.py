#!/usr/bin/env python3
"""hold_guards.py: automate held-work follow-ups so built branches never sit waiting on small steps:
  1. retry-proofs: retry a held line whose newest note says medium timed out / needs proof, one at a time,
     via gate-branch.sh --tier medium (taking out/cut.lock, never while a cut is running/in checks).
  2. prereq-rebases: when a held action's prerequisite (deps.py) lands in a published build and the held line
     says it waits for it, queue a rebase brief onto that trial branch.
  3. conflict-rebase: called by train.sh when a branch is left out for a merge conflict; queues one rebase
     brief per (branch, trial).
Builders default to BL_FIX_BUILDER (agys); undo-module paths (BL_FIX_OPUS_PATHS) route to opus.
"""
import argparse, glob, json, os, re, subprocess, sys, time
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import blconfig as C, stagerule, deps, landqueue

NEED_PROOF_RE = re.compile(
    r"(?:medium\s+timed\s+out|timed\s+out\s+waiting\s+for\s+(?:queued\s+)?medium|"
    r"needs\s+(?:server\s+)?medium|needs\s+proof)", re.I)
DATED_NOTE_RE = re.compile(r"\d{1,2}\s+[A-Z][a-z]{2}\s+\d{2}:\d{2}:")
WAIT_PHRASE_RE = r"(?:waits?\s+for|after|behind|blocked\s+by|merges?\s+after|rebase\s+after|rewrites\b[^|]*)"
OPUS_DEFAULT = ("src/editor/workspace/undoHistory,src/editor/workspace/sharing.ts,"
                "src/editor/workspace/narrow.ts,src/editor/workspace/scope.ts,"
                "src/editor/workspace/apply.ts,docs/UNDO-RULES.md")


def _cfg():
    data = os.environ.get("BL_DATA") or C.DATA
    qdir = os.environ.get("BL_QUEUE") or os.path.join(data, "job-queue")
    out = os.environ.get("BL_OUT") or C.OUT or os.path.dirname(qdir)
    landq = os.environ.get("BL_LANDQ") or os.path.join(out, "land-queue.txt")
    bp = os.environ.get("BL_BRANCH_PREFIX") or C.BRANCH_PREFIX
    builder = os.environ.get("BL_FIX_BUILDER") or "agys"
    opus_paths = [p.strip() for p in os.environ.get("BL_FIX_OPUS_PATHS", OPUS_DEFAULT).split(",") if p.strip()]
    return dict(data=data, qdir=qdir, out=out, landq=landq, bp=bp, builder=builder, opus_paths=opus_paths)


def choose_builder(files, default_builder=None, opus_paths=None):
    cfg = _cfg()
    b = default_builder or cfg["builder"]
    ops = opus_paths if opus_paths is not None else cfg["opus_paths"]
    return "opus" if any(fp.startswith(op) for fp in (files or []) for op in ops) else b


def train_section_lines(text):
    lines = text.splitlines()
    for i, l in enumerate(lines):
        if "TRAIN START" in l:
            return lines[i + 1:]
    return lines


def newest_note(line):
    segs = [x.strip() for x in line.split("|") if x.strip()]
    notes = [x for x in segs[2:] if DATED_NOTE_RE.search(x)]
    return notes[-1] if notes else (segs[2] if len(segs) > 2 else line)


def line_action(line):
    segs = [x.strip() for x in line.split("|")]
    ids = stagerule.action_ids(segs[0]) if segs else set()
    if not ids:
        ids = stagerule.action_ids(line)
    return sorted(ids, key=stagerule.anum)[0] if ids else ""


def pid_alive(pid):
    try:
        p = int(pid)
    except (TypeError, ValueError):
        return False
    if p <= 0:
        return False
    if os.name == "nt":
        try:
            r = subprocess.run(["tasklist", "/FI", f"PID eq {p}"], capture_output=True, text=True, timeout=5)
            return re.search(rf"\b{p}\b", r.stdout) is not None
        except Exception:
            return False
    try:
        os.kill(p, 0)
        return True
    except OSError:
        return False


def _read_kv(path):
    kv = {}
    for l in stagerule.read(path).splitlines():
        k, sep, v = l.partition("=")
        if sep:
            kv[k.strip()] = v.strip()
    return kv


def cut_lock_info(out_dir):
    lock = os.environ.get("CUT_LOCK") or os.path.join(out_dir, "cut.lock")
    if not os.path.isfile(lock):
        return None
    kv = _read_kv(lock)
    if pid_alive(kv.get("pid")) or pid_alive(kv.get("winpid")):
        return kv
    return None


def train_lock_alive(out_dir):
    tlock = os.path.join(out_dir, "train.lock")
    return os.path.isfile(tlock) and pid_alive(stagerule.read(tlock).strip())


def active_proof_state(data_dir=None, out_dir=None):
    """Return active proof metadata dict if a proof retry or cut-locked proof is running, else None."""
    cfg = _cfg()
    data_dir = data_dir or cfg["data"]
    out_dir = out_dir or cfg["out"]
    sp = os.path.join(data_dir, "proof-retry.state")
    if os.path.isfile(sp):
        try:
            st = json.loads(stagerule.read(sp) or "{}")
            if pid_alive(st.get("pid")):
                return st
        except Exception:
            pass
    lk = cut_lock_info(out_dir)
    if lk and lk.get("phase") == "proof":
        return lk
    return None


def take_cut_lock(out_dir, branch):
    lock = os.environ.get("CUT_LOCK") or os.path.join(out_dir, "cut.lock")
    if cut_lock_info(out_dir):
        return False
    if os.path.isfile(lock):
        try:
            os.remove(lock)
        except OSError:
            return False
    os.makedirs(os.path.dirname(os.path.abspath(lock)), exist_ok=True)
    pid = os.getpid()
    body = (f"pid={pid}\nwinpid={pid if os.name == 'nt' else ''}\nbuild=proof\n"
            f"branch={branch}\nstart={int(time.time())}\n"
            f"started={datetime.now().strftime('%d %b %H:%M').lstrip('0')}\nphase=proof\n")
    try:
        fd = os.open(lock, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
        with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as fh:
            fh.write(body)
        return True
    except FileExistsError:
        return False


def release_cut_lock(out_dir):
    lock = os.environ.get("CUT_LOCK") or os.path.join(out_dir, "cut.lock")
    if os.path.isfile(lock) and _read_kv(lock).get("pid") == str(os.getpid()):
        try:
            os.remove(lock)
        except OSError:
            pass


def _all_brief_texts(qdir):
    out = {}
    for d in (qdir, os.path.join(qdir, "started")):
        for p in glob.glob(os.path.join(d, "*")):
            if os.path.isfile(p) and re.search(r"\.md(\.|$)", p):
                out[p] = stagerule.read(p)
    return out


def _running_work_jobs(data_dir):
    rows = []
    for l in stagerule.read(os.path.join(data_dir, "jobs.tsv")).splitlines():
        c = l.split("\t")
        if len(c) >= 8 and c[7].strip() in ("started", "running") and not landqueue.is_check_job(c[3].strip(), c[6].strip()):
            rows.append(c)
    return rows


def _update_land_line(landq, branch, transform):
    raw = stagerule.read(landq)
    if not raw:
        return False
    br_re = re.compile(r"(?<![\w/-])" + re.escape(branch) + r"(?![\w/-])")
    changed = False
    out = []
    for l in raw.splitlines():
        if not l.lstrip().startswith("#") and br_re.search(l):
            nl = transform(l)
            if nl != l:
                changed = True
            out.append(nl)
        else:
            out.append(l)
    if changed:
        with open(landq, "w", encoding="utf-8", newline="\n") as fh:
            fh.write("\n".join(out) + ("\n" if raw.endswith("\n") else ""))
    return changed


def _branch_files(repo, trial, branch):
    if not (repo and os.path.isdir(repo)):
        return []
    try:
        r = subprocess.run(["git", "-C", repo, "diff", "--name-only", f"{trial}...{branch}"],
                           capture_output=True, text=True, timeout=15)
        if r.returncode == 0:
            return [x.strip() for x in r.stdout.splitlines() if x.strip()]
    except Exception:
        pass
    return []


def queue_rebase_brief(branch, action, trial, reason, qdir=None, landq=None, files=None,
                       dry=False, hold_note=None, data_dir=None, repo=None):
    """Single place to queue a rebase brief (layer=fix, Neon default, Opus for undo-module files).
    Idempotent per (branch, trial). Returns written brief path or '' if skipped."""
    cfg = _cfg()
    qdir = qdir or cfg["qdir"]
    landq = landq or cfg["landq"]
    data_dir = data_dir or cfg["data"]
    bp = cfg["bp"]
    texts = _all_brief_texts(qdir)
    tag = f"rebase-of={branch}"
    for p, t in texts.items():
        if re.search(r"[/\\]8\d-", p):
            continue
        if (tag in t and f"base={trial}" in t) or (branch in t and f"base={trial}" in t and "layer=fix" in t):
            return ""
    busy = [r[3] for r in _running_work_jobs(data_dir)
            if (action and r[4].strip() == action) or (len(r) > 5 and r[5].strip() == branch)]
    if busy:
        print(f"hold-guards: rebase for {branch} waits: {busy[0]} is running")
        return ""
    flist = list(files or []) or _branch_files(repo, trial, branch)
    builder = choose_builder(flist)
    touches = ",".join(sorted(set(flist))[:12]) or "src"
    m_num = re.search(r"trial-(\d+)$", trial)
    t_tag = m_num.group(1) if m_num else re.sub(r"[^A-Za-z0-9._-]", "-", trial.split("/")[-1])
    stem = (action.lower() if action else re.sub(r"[^A-Za-z0-9._-]", "-", branch.split("/")[-1])[:24])
    name = re.sub(r"[^A-Za-z0-9._-]", "-", f"{stem}-on-{t_tag}")[:48]
    if any(f"name={name} " in t for t in texts.values()):
        short = re.sub(r"[^A-Za-z0-9._-]", "-", branch.split("/")[-1])[:22]
        name = re.sub(r"[^A-Za-z0-9._-]", "-", f"{short}-on-{t_tag}")[:48]
    new_branch = f"{bp}/{name}"
    act_hdr = f" action={action}" if action else ""
    why_clean = " ".join((reason or f"rebase {branch} onto {trial}").replace('"', "'").split())
    body = (f'<!-- queue: layer=fix builder={builder} name={name}{act_hdr} size=S why="{why_clean}" '
            f'touches={touches} base={trial} overlap=ok {tag} -->\n'
            f"# {action or branch}: bring {branch} onto {trial} and resolve conflicts\n"
            f"Reason: {why_clean}.\n"
            f"Make `{new_branch}` from `{trial}`, merge `{branch}`, resolve every conflict keeping both sides' "
            "behaviour (read the commits on both sides first; never drop a test). Run tsc, the branch's own tests "
            "and the affected tests, then the medium on your tip. Land-queue line "
            f"`{action + ' | ' if action else ''}{new_branch} <sha> | ...` that replaces the held line of "
            f"{branch}. Five-part report.\n")
    path = os.path.join(qdir, f"02-{name}.md")
    print(f"hold-guards: queued rebase {name} ({builder}) for {branch} onto {trial}: {why_clean}")
    if dry:
        return path
    os.makedirs(qdir, exist_ok=True)
    with open(path, "w", encoding="utf-8", newline="\n") as fh:
        fh.write(body)
    stamp = datetime.now().strftime("%d %b %H:%M").lstrip("0")
    note = hold_note or f"{why_clean}; rebase job {name} queued ({builder})"
    _update_land_line(landq, branch, lambda l: (
        f"HOLD {l[5:] if l.startswith('HOLD ') else l} | auto {stamp}: {note}"
    ))
    return path


def _extract_fail_reason(output, rc):
    for pat in (r"^GATE:\s*FAIL\b.*", r"^\s*(?:proof|tsc|paper):\s*.*", r"^gate:\s*CONFLICTS\b.*"):
        m = re.search(pat, output or "", re.M)
        if m:
            return m.group(0).strip()[:160]
    lines = [l.strip() for l in (output or "").splitlines() if l.strip()]
    return (lines[-1][:160] if lines else f"gate-branch exited {rc}")


def finish_proof(branch, action, sha, trial, rc, output, log_path="", landq=None, qdir=None, data_dir=None, dry=False):
    cfg = _cfg()
    landq = landq or cfg["landq"]
    qdir = qdir or cfg["qdir"]
    data_dir = data_dir or cfg["data"]
    stamp = datetime.now().strftime("%d %b %H:%M").lstrip("0")
    is_green = (rc == 0 and "GATE: FAIL" not in (output or ""))
    if is_green:
        print(f"hold-guards: proof GREEN for {branch} ({sha}) on {trial}; lifting HOLD")
        if not dry:
            def _lift(l):
                core = l[5:] if l.startswith("HOLD ") else l
                return f"{core} | auto {stamp}: medium green at {sha} on {trial}"
            _update_land_line(landq, branch, _lift)
        return "green"
    reason = _extract_fail_reason(output, rc)
    print(f"hold-guards: proof RED for {branch} on {trial}: {reason}")
    if not dry:
        _update_land_line(landq, branch, lambda l: (
            f"HOLD {l[5:] if l.startswith('HOLD ') else l} | auto {stamp}: medium red on {trial}: {reason}"
        ))
    files = sorted(set(re.findall(r"`?((?:src|tests|tools|docs)/[\w./-]+\.\w+)", output or "")))
    if "merge=conflict" in (output or "") or "CONFLICTS" in (output or ""):
        queue_rebase_brief(branch, action, trial, f"merge conflict on {trial}", qdir=qdir, landq=landq,
                           files=files, dry=dry, data_dir=data_dir)
    else:
        cmd = [sys.executable, os.path.join(HERE, "fix-from-checks.py"), "--proof-fail",
               "--branch", branch, "--action", action or "A0", "--trial", trial,
               "--reason", reason, "--files", ",".join(files), "--log", log_path]
        if dry:
            cmd.append("--dry-run")
        env = os.environ.copy()
        env.update(BL_DATA=data_dir, BL_QUEUE=qdir, BL_LANDQ=landq)
        r = subprocess.run(cmd, env=env, capture_output=True, text=True)
        if r.stdout.strip():
            print(r.stdout.strip())
    return "red"


def run_proof(branch, action, sha, trial, data_dir=None, out_dir=None, landq=None, qdir=None, dry=False):
    cfg = _cfg()
    data_dir = data_dir or cfg["data"]
    out_dir = out_dir or cfg["out"]
    landq = landq or cfg["landq"]
    qdir = qdir or cfg["qdir"]
    if not take_cut_lock(out_dir, branch):
        print(f"hold-guards: skipped proof for {branch}: cut.lock held")
        return 0
    state_path = os.path.join(data_dir, "proof-retry.state")
    log_path = os.path.join(data_dir, f"proof-retry-{re.sub(r'[^A-Za-z0-9._-]', '-', branch.split('/')[-1])}.log")
    try:
        os.makedirs(data_dir, exist_ok=True)
        with open(state_path, "w", encoding="utf-8") as fh:
            json.dump(dict(pid=os.getpid(), branch=branch, action=action, sha=sha, trial=trial,
                           started=int(time.time())), fh)
        gate_cmd = (os.environ.get("BL_GATE_BRANCH_CMD") or os.path.join(out_dir, "gate-branch.sh")).replace(os.sep, "/")   # bash takes no backslash paths
        gitbash = "C:/Program Files/Git/bin/bash.exe"   # plain "bash" on Windows can be WSL, which cannot run C:/ paths
        bash = os.environ.get("BL_BASH") or (gitbash if os.path.exists(gitbash) else (C.BASH or "bash"))
        r = subprocess.run([bash, gate_cmd, branch, trial, "--tier", "medium"],
                           capture_output=True, text=True)
        out_text = (r.stdout or "") + ("\n" + r.stderr if r.stderr else "")
        with open(log_path, "w", encoding="utf-8", newline="\n") as fh:
            fh.write(out_text)
        finish_proof(branch, action, sha, trial, r.returncode, out_text, log_path=log_path,
                     landq=landq, qdir=qdir, data_dir=data_dir, dry=dry)
        return r.returncode
    finally:
        if os.path.isfile(state_path):
            try:
                os.remove(state_path)
            except OSError:
                pass
        release_cut_lock(out_dir)


def retry_proofs(data_dir=None, out_dir=None, landq=None, qdir=None, dry=False, sync_run=False):
    cfg = _cfg()
    data_dir = data_dir or cfg["data"]
    out_dir = out_dir or cfg["out"]
    landq = landq or cfg["landq"]
    qdir = qdir or cfg["qdir"]
    bp = cfg["bp"]
    if cut_lock_info(out_dir) or train_lock_alive(out_dir) or active_proof_state(data_dir, out_dir):
        return False
    pub_num, _ = landqueue.latest_published()
    if not pub_num:
        return False
    trial = f"{bp}/trial-{pub_num}"
    running = _running_work_jobs(data_dir)
    for l in train_section_lines(stagerule.read(landq)):
        s = l.strip()
        if not s or s.startswith("#") or "# KEPT" in s or not s.startswith("HOLD "):
            continue
        if not NEED_PROOF_RE.search(newest_note(s)):
            continue
        br, sha = stagerule.branch_sha(s)
        if not br:
            continue
        act = line_action(s)
        if any((act and r[4].strip() == act) or (len(r) > 5 and r[5].strip() == br) for r in running):
            continue
        print(f"hold-guards: starting proof retry for {br} ({act or '?'}) on {trial}")
        if dry:
            return True
        if sync_run or os.environ.get("BL_PROOF_SYNC") == "1":
            run_proof(br, act, sha or "unknown", trial, data_dir=data_dir, out_dir=out_dir, landq=landq, qdir=qdir)
        else:
            cmd = [sys.executable, os.path.abspath(__file__), "run-proof",
                   "--branch", br, "--action", act, "--sha", sha or "unknown", "--trial", trial]
            kw = dict(stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL)
            if os.name == "nt":
                kw["creationflags"] = getattr(subprocess, "DETACHED_PROCESS", 0) | getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0)
            else:
                kw["start_new_session"] = True
            subprocess.Popen(cmd, **kw)
        return True
    return False


def prereq_rebases(data_dir=None, out_dir=None, landq=None, qdir=None, dry=False):
    cfg = _cfg()
    data_dir = data_dir or cfg["data"]
    out_dir = out_dir or cfg["out"]
    landq = landq or cfg["landq"]
    qdir = qdir or cfg["qdir"]
    bp = cfg["bp"]
    pub_num, _ = landqueue.latest_published()
    if not pub_num:
        return 0
    issues_raw = json.loads(stagerule.read(os.path.join(data_dir, "snapshot", "issues.json")) or "[]")
    own = stagerule.own_issues(issues_raw)
    waits_map = deps.waits(issues_raw, own)
    _, actions, *_ = stagerule.parse_register()
    status_map = {x["id"]: x["status"] for x in actions}
    land_done = stagerule.parse_land(os.path.join(out_dir, "land-queue-done.txt"))
    trial = f"{bp}/trial-{pub_num}"
    wrote = 0
    for l in train_section_lines(stagerule.read(landq)):
        s = l.strip()
        if not s or s.startswith("#") or "# KEPT" in s or not s.startswith("HOLD "):
            continue
        act = line_action(s)
        br, _ = stagerule.branch_sha(s)
        if not (act and br):
            continue
        prereqs = waits_map.get(act, [])
        if not prereqs or deps.open_waits(act, waits_map, status_map):
            continue
        if re.search(r"rebase\s+job\s+\S+\s+queued", newest_note(s), re.I):
            continue
        matched = []
        for p in prereqs:
            published_p = stagerule.finished(status_map.get(p, "")) or bool(land_done.get(p))
            if published_p and re.search(rf"{WAIT_PHRASE_RE}\s*{re.escape(p)}\b", s, re.I):
                matched.append(p)
        if not matched:
            continue
        pstr = "/".join(matched)
        res = queue_rebase_brief(br, act, trial, f"{act} waited for {pstr}, which is published in {pub_num}",
                                 qdir=qdir, landq=landq, dry=dry, data_dir=data_dir)
        if res:
            wrote += 1
    return wrote


def conflict_rebase(branch, trial, qdir=None, landq=None, repo=None, data_dir=None, dry=False):
    cfg = _cfg()
    qdir = qdir or cfg["qdir"]
    landq = landq or cfg["landq"]
    data_dir = data_dir or cfg["data"]
    act = ""
    br_re = re.compile(r"(?<![\w/-])" + re.escape(branch) + r"(?![\w/-])")
    for l in train_section_lines(stagerule.read(landq)):
        if not l.lstrip().startswith("#") and br_re.search(l):
            act = line_action(l)
    return queue_rebase_brief(branch, act, trial, f"merge conflict on {trial}",
                              qdir=qdir, landq=landq, repo=repo, data_dir=data_dir, dry=dry)


def main():
    ap = argparse.ArgumentParser(description="Held-work guards: proof retry, prerequisite rebase, train conflict rebase.")
    sub = ap.add_subparsers(dest="cmd", required=True)
    sp = sub.add_parser("sync")
    sp.add_argument("--dry-run", action="store_true")
    sp.add_argument("--sync-proof", action="store_true")
    rp = sub.add_parser("run-proof")
    rp.add_argument("--branch", required=True); rp.add_argument("--action", default="")
    rp.add_argument("--sha", default="unknown"); rp.add_argument("--trial", required=True)
    rp.add_argument("--dry-run", action="store_true")
    cp = sub.add_parser("conflict-rebase")
    cp.add_argument("branch"); cp.add_argument("trial")
    cp.add_argument("--queue"); cp.add_argument("--land"); cp.add_argument("--repo")
    cp.add_argument("--dry-run", action="store_true")
    a = ap.parse_args()
    if a.cmd == "sync":
        p_started = retry_proofs(dry=a.dry_run, sync_run=a.sync_proof)
        r_count = prereq_rebases(dry=a.dry_run)
        if not p_started and not r_count:
            print("hold-guards: nothing new")
    elif a.cmd == "run-proof":
        sys.exit(run_proof(a.branch, a.action, a.sha, a.trial, dry=a.dry_run))
    elif a.cmd == "conflict-rebase":
        res = conflict_rebase(a.branch, a.trial, qdir=a.queue, landq=a.land, repo=a.repo, dry=a.dry_run)
        if not res:
            print(f"hold-guards: rebase already queued or skipped for {a.branch} on {a.trial}")


if __name__ == "__main__":
    main()
