#!/usr/bin/env python3
"""landqueue.py: one place for land-queue git checks, publish sweep (issue 15), orphan branch detection and
collection-time queueing (issue 16). Pure config-driven paths from blconfig.py; never hard-codes project names.
CLI:
  python landqueue.py sweep [--repo DIR] [--build N] [--sha SHA] [--queue FILE] [--done FILE] [--dry-run]
  python landqueue.py queue-collected JOB EXIT_TEXT BRANCH SHA REPORT_PATH
  python landqueue.py orphans [--days N]
"""
import argparse, glob, os, re, subprocess, sys, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import blconfig as C, stagerule

BP = C.BRANCH_PREFIX
EXIT0_RE = re.compile(r"^\s*exit[\s=]+0(?:\b|$)", re.I)
HOLD_RE = re.compile(r"\bHOLD\b")
MERGED_RE = re.compile(r"merged in (?:the )?build \d+", re.I)

def is_ancestor(repo, sha, pub_ref):
    if not (repo and sha and pub_ref): return False
    try:
        r = subprocess.run(["git", "-C", repo, "merge-base", "--is-ancestor", sha, pub_ref],
                           capture_output=True, timeout=15)
        return r.returncode == 0
    except Exception:
        return False

def latest_published(repo=None):
    pubs = stagerule.published_builds()
    if not pubs: return 0, ""
    b = max(pubs); sha = pubs[b]
    if not sha and repo:
        try:
            r = subprocess.run(["git", "-C", repo, "rev-parse", "origin/main"], capture_output=True, text=True, timeout=10)
            if r.returncode == 0: sha = r.stdout.strip()
        except Exception: pass
    return b, sha

def _append_lines(path, lines):
    if not lines: return
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    need_nl = False
    if os.path.exists(path) and os.path.getsize(path) > 0:
        with open(path, "rb") as f:
            f.seek(-1, os.SEEK_END)
            need_nl = f.read(1) not in (b"\n", b"\r")
    with open(path, "a", encoding="utf-8", newline="\n") as f:
        if need_nl: f.write("\n")
        for l in lines: f.write(l + "\n")

def sweep(queue_path=None, done_path=None, repo=None, build=None, sha=None, dry_run=False):
    queue_path = queue_path or os.path.join(C.OUT, "land-queue.txt")
    done_path = done_path or os.path.join(C.OUT, "land-queue-done.txt")
    repo = repo or os.environ.get("BL_BUILD_REPO") or C.HOME
    if not build or not sha:
        pb, ps = latest_published(repo)
        build = build or pb
        sha = sha or ps
    if not sha or not os.path.isfile(queue_path):
        return dict(build=build, sha=sha, moved=[], kept=0)
    with open(queue_path, "rb") as f: raw_b = f.read()
    crlf = b"\r\n" in raw_b
    lines = raw_b.decode("utf-8", errors="replace").replace("\r\n", "\n").splitlines()
    kept, moved = [], []
    for line in lines:
        s = line.strip()
        if not s or s.startswith("#") or HOLD_RE.search(s):
            kept.append(line); continue
        _, commit = stagerule.branch_sha(line)
        if commit and is_ancestor(repo, commit, sha):
            out = line if MERGED_RE.search(line) else f"{line.rstrip()} | merged in build {build}"
            moved.append(out)
        else:
            kept.append(line)
    if moved and not dry_run:
        _append_lines(done_path, moved)
        body = ("\n".join(kept) + ("\n" if kept else ""))
        tmp = queue_path + ".sweep.tmp"
        with open(tmp, "w", encoding="utf-8", newline="") as f:
            f.write(body.replace("\n", "\r\n") if crlf else body)
        os.replace(tmp, queue_path)
    return dict(build=build, sha=sha, moved=moved, kept=len(kept))

def _match_job_row(job, kind, name):
    return job in (name, f"{kind}-{name}", f"job{name}") or (job.startswith("job") and job[3:] == name)

def _job_row(job, jobs_path):
    row = None
    for l in stagerule.read(jobs_path).splitlines():
        c = l.split("\t")
        if len(c) >= 8 and _match_job_row(job, c[2].strip(), c[3].strip()):
            row = c
    return row

def _job_action(job, jobs_path):
    row = _job_row(job, jobs_path)
    return row[4].strip() if row else ""

def is_check_job(name, brief_path=""):
    """Return True if a job is a read-only review/test check (not a code-editing build job)."""
    n = (name or "").strip()
    if re.match(r"^(?:[a-z0-9]+-)?(?:rv|rev|ts|jobts)-", n):
        return True
    bp = stagerule.resolve_brief_path((brief_path or "").strip())
    if bp and "layer=check" in (stagerule.read(bp).splitlines() or [""])[0]:
        return True
    return False

def is_tooling_job(brief_path=""):
    """Return True if a job's brief declares layer=tooling (edits tracker/tooling, not product branches)."""
    bp = stagerule.resolve_brief_path((brief_path or "").strip())
    return bool(bp and "layer=tooling" in (stagerule.read(bp).splitlines() or [""])[0])

def is_build_job(job, jobs_path=None):
    """Return (True, action) if job is a product build job (not check or tooling) per jobs.tsv, else (False, '')."""
    jobs_path = jobs_path or os.path.join(C.DATA, "jobs.tsv")
    row = _job_row(job, jobs_path)
    if row:
        name = row[3].strip()
        if is_check_job(name, row[6].strip()) or is_tooling_job(row[6].strip()):
            return False, ""
        return True, row[4].strip()
    if is_check_job(job):
        return False, ""
    kinds = set((os.environ.get("BL_SIDE_CHECK_KINDS") or "agy agys opus").split())
    return (job.split("-", 1)[0] in kinds), ""

def extract_report(log_path, out_md_path):
    """Convert a (possibly UTF-16) job log to UTF-8, save the report as out_md_path, and return (branch, sha)."""
    try:
        raw = open(log_path, "rb").read()
    except OSError:
        return "", ""
    if not raw:
        return "", ""
    if raw.startswith((b"\xff\xfe", b"\xfe\xff")):
        text = raw.decode("utf-16", errors="replace")
    elif b"\x00" in raw[:4096]:
        enc = "utf-16-be" if raw[0:1] == b"\x00" else "utf-16-le"
        text = raw.decode(enc, errors="replace")
    else:
        text = raw.decode("utf-8", errors="replace")
    text = text.replace("\r\n", "\n").replace("\r", "\n")
    # Save from the last five-part report marker if present, else the full converted log
    m = None
    for cand in re.finditer(r"(?im)^(?:#{1,3}\s*(?:result|report|1\.\s*result)|result\s*:)", text):
        m = cand
    report_text = text[m.start():].strip() if m else text.strip()
    if out_md_path and report_text:
        os.makedirs(os.path.dirname(os.path.abspath(out_md_path)), exist_ok=True)
        with open(out_md_path, "w", encoding="utf-8", newline="\n") as f:
            f.write(report_text + "\n")
    br, sha = stagerule.branch_sha(report_text)
    if not (br and sha):
        br, sha = stagerule.branch_sha(text)
    return br, sha

def queue_collected(job, exit_text, branch, sha, report_path, queue_path=None, done_path=None, jobs_path=None, repo=None, pub_sha=None):
    if not EXIT0_RE.match((exit_text or "").strip()): return False, "exit not 0"
    branch = (branch or "").strip(); sha = (sha or "").strip()
    if not branch or not re.fullmatch(r"[0-9a-f]{7,40}", sha): return False, "missing branch or sha"
    rep = stagerule.read(report_path) if report_path else ""
    if not rep or branch not in rep or sha[:7] not in rep:
        return False, "branch or sha not in report"
    queue_path = queue_path or os.path.join(C.OUT, "land-queue.txt")
    done_path = done_path or os.path.join(C.OUT, "land-queue-done.txt")
    jobs_path = jobs_path or os.path.join(C.DATA, "jobs.tsv")
    ok_build, act = is_build_job(job, jobs_path)
    if not ok_build: return False, "not a product build job"
    repo = repo or os.environ.get("BL_BUILD_REPO") or C.HOME
    existing = stagerule.read(queue_path) + "\n" + stagerule.read(done_path)
    if branch in existing or sha[:7] in existing: return False, "already queued"
    if pub_sha is None: _, pub_sha = latest_published(repo)
    if pub_sha and is_ancestor(repo, sha, pub_sha): return False, "already published"
    line = f"HOLD {act} | {branch} {sha} | queued at collection, awaiting review" if act else f"HOLD {branch} {sha} | queued at collection, awaiting review"
    _append_lines(queue_path, [line])
    return True, line

def _norm_branch(raw_br):
    b = (raw_br or "").strip()
    if b.startswith("server/"): return f"{BP}/{b[len('server/'):]}"
    if b.startswith(C.PC2 + "/"): return b[len(C.PC2) + 1:]
    return b

def orphan_branches(data_dir=None, queue_path=None, done_path=None, repo=None, pub_sha=None, days=7):
    data_dir = data_dir or C.DATA
    queue_path = queue_path or os.path.join(C.OUT, "land-queue.txt")
    done_path = done_path or os.path.join(C.OUT, "land-queue-done.txt")
    repo = repo or os.environ.get("BL_BUILD_REPO") or C.HOME
    if pub_sha is None: _, pub_sha = latest_published(repo)
    cut = time.strftime("%Y-%m-%d", time.localtime(time.time() - days * 86400))
    last_state, last_brief, ended_rows = {}, {}, []
    for l in stagerule.read(os.path.join(data_dir, "jobs.tsv")).splitlines():
        c = l.split("\t")
        if len(c) < 8: continue
        k, name, brief, st = c[2].strip(), c[3].strip(), c[6].strip(), c[7].strip()
        for key in (name, f"{k}-{name}"):
            last_state[key] = st
            last_brief[key] = brief
        if c[0][:10] >= cut and st == "ended":
            ended_rows.append((k, name))
    candidates = {}   # job -> (branch, sha)
    idx_path = os.path.join(data_dir, "collected", "index.tsv")
    for l in stagerule.read(idx_path).splitlines():
        c = l.split("\t")
        if len(c) < 4 or c[0][:10] < cut: continue
        job, ex, br_sha = c[1].strip(), c[2].strip(), c[3].strip()
        if not EXIT0_RE.match(ex) or "@" not in br_sha or br_sha.endswith("@no branch"): continue
        if job in last_state and last_state[job] != "ended": continue
        br, sha = br_sha.rsplit("@", 1)
        if re.fullmatch(r"[0-9a-f]{7,40}", sha):
            candidates[job] = (_norm_branch(br), sha)
    for k, name in ended_rows:
        full = f"{k}-{name}"
        if name in candidates or full in candidates: continue
        for dname in (full, name):
            for rp in sorted(glob.glob(os.path.join(data_dir, "collected", dname, "*.md"))):
                br, sha = stagerule.branch_sha(stagerule.read(rp))
                if br and sha:
                    candidates[dname] = (_norm_branch(br), sha); break
            if full in candidates or name in candidates: break
    queued_text = stagerule.read(queue_path) + "\n" + stagerule.read(done_path)
    orphans = []
    for job, (br, sha) in sorted(candidates.items()):
        brief = last_brief.get(job, "")
        if is_check_job(job, brief) or is_tooling_job(brief): continue
        if sha[:7] in queued_text or br in queued_text: continue
        if pub_sha and is_ancestor(repo, sha, pub_sha): continue
        orphans.append(dict(job=job, branch=br, sha=sha))
    return orphans

def main():
    ap = argparse.ArgumentParser(description="Land-queue sweep, collection queueing, and orphan checks.")
    sub = ap.add_subparsers(dest="cmd", required=True)
    sp = sub.add_parser("sweep")
    sp.add_argument("--repo"); sp.add_argument("--build", type=int); sp.add_argument("--sha")
    sp.add_argument("--queue"); sp.add_argument("--done"); sp.add_argument("--dry-run", action="store_true")
    qp = sub.add_parser("queue-collected")
    qp.add_argument("job"); qp.add_argument("exit_text"); qp.add_argument("branch"); qp.add_argument("sha"); qp.add_argument("report_path")
    op = sub.add_parser("orphans"); op.add_argument("--days", type=int, default=7)
    ep = sub.add_parser("extract-report"); ep.add_argument("log_path"); ep.add_argument("out_md_path")
    bp = sub.add_parser("is-build-job"); bp.add_argument("job"); bp.add_argument("--jobs")
    a = ap.parse_args()
    if a.cmd == "sweep":
        r = sweep(a.queue, a.done, a.repo, a.build, a.sha, a.dry_run)
        if r["moved"]:
            print(f"publish-sweep{' (dry)' if a.dry_run else ''}: moved {len(r['moved'])} merged line(s) for build {r['build']}")
    elif a.cmd == "queue-collected":
        ok, msg = queue_collected(a.job, a.exit_text, a.branch, a.sha, a.report_path)
        if ok: print(f"queued at collection: {msg}")
    elif a.cmd == "orphans":
        for o in orphan_branches(days=a.days):
            print(f"{o['job']}\t{o['branch']}@{o['sha']}")
    elif a.cmd == "extract-report":
        br, sha = extract_report(a.log_path, a.out_md_path)
        if br and sha: print(f"{br}\t{sha}")
    elif a.cmd == "is-build-job":
        ok, act = is_build_job(a.job, a.jobs)
        if not ok: sys.exit(1)
        if act: print(act)

if __name__ == "__main__":
    main()
