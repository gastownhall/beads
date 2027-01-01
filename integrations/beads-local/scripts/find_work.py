#!/usr/bin/env python3
"""find_work.py: find open register actions nobody is on (no queued brief, no running job,
no active land-queue line) and automatically write Neon fix briefs for window-check GAP verdicts.
Single choke point used by sync-loop.sh, selfcheck.py (and alerts.py via selfcheck.txt), and pages/tabs.py.
"""
import argparse, glob, os, re, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import blconfig as C, stagerule, landqueue, hold_guards

GAP_RE = re.compile(
    r"(?:(\b[A-Za-z]\d+)\s+)?window\s+verdict\s+GAP\s+on\s+build\s+(\d+)\s*\(([^)]+)\)",
    re.I,
)
STANDING_PREFIXES = ("standing", "in force")


def _cfg(data_dir=None, out_dir=None, qdir=None, landq=None):
    data = data_dir or os.environ.get("BL_DATA") or C.DATA
    q = qdir or os.environ.get("BL_QUEUE") or os.path.join(data, "job-queue")
    out = out_dir or os.environ.get("BL_OUT") or C.OUT or os.path.dirname(q)
    lq = landq or os.environ.get("BL_LANDQ") or os.path.join(out, "land-queue.txt")
    bp = os.environ.get("BL_BRANCH_PREFIX") or C.BRANCH_PREFIX
    builder = os.environ.get("BL_FIX_BUILDER") or "agys"
    runs = os.environ.get("BL_SERVER_RUNS") or "the job server runs folder"
    pc2_reviews = os.environ.get("BL_PC2_REVIEWS") or ""
    return dict(data=data, qdir=q, out=out, landq=lq, bp=bp, builder=builder,
                runs=runs, pc2_reviews=pc2_reviews)


def _covered_actions(data_dir, qdir, landq):
    covered = set()
    # 1. Queued non-check briefs in qdir/*.md
    for p in glob.glob(os.path.join(qdir, "*.md")):
        if not os.path.isfile(p):
            continue
        first = (stagerule.read(p).splitlines() or [""])[0]
        if "layer=check" in first:
            continue
        m = re.search(r"\baction=(\S+)", first)
        if m:
            covered.update(stagerule.action_ids(m.group(1)))
    # 2. Running/started non-check jobs in jobs.tsv
    for l in stagerule.read(os.path.join(data_dir, "jobs.tsv")).splitlines():
        c = l.split("\t")
        if len(c) < 8 or c[7].strip() not in ("started", "running"):
            continue
        if landqueue.is_check_job(c[3].strip(), c[6].strip()):
            continue
        covered.update(stagerule.action_ids(c[4]))
    # 3. Active lines in land-queue.txt (train section, non-comment, non-# KEPT)
    raw_lq = stagerule.read(landq)
    if raw_lq:
        for l in hold_guards.train_section_lines(raw_lq):
            s = l.strip()
            if not s or s.startswith("#") or "# KEPT" in s:
                continue
            covered.update(stagerule.action_ids(s))
    return covered


def find_unclaimed(data_dir=None, out_dir=None, qdir=None, landq=None, actions=None):
    """Return open register action dicts that have no queued brief, no running job, and no land-queue line."""
    cfg = _cfg(data_dir=data_dir, out_dir=out_dir, qdir=qdir, landq=landq)
    if actions is None:
        _, actions, *_ = stagerule.parse_register()
    covered = _covered_actions(cfg["data"], cfg["qdir"], cfg["landq"])
    out = []
    for a in actions:
        st = (a.get("status") or "").strip()
        if stagerule.finished(st) or st.lower().startswith(STANDING_PREFIXES):
            continue
        if a["id"] not in covered:
            out.append(a)
    out.sort(key=lambda x: stagerule.anum(x["id"]))
    return out


def format_unclaimed_finding(unclaimed, preview=20):
    if not unclaimed:
        return ""
    ids = [a["id"] for a in unclaimed]
    tail = "..." if len(ids) > preview else ""
    return (f"unclaimed: {len(ids)} open action(s) with no brief, running job or land-queue line: "
            f"{', '.join(ids[:preview])}{tail}")


def gap_info(status):
    """Parse '(check_job, build_num, gap_text)' from a register status saying 'window verdict GAP on build N (...)'."""
    m = GAP_RE.search(status or "")
    if not m:
        return None
    return (m.group(1) or "").strip(), m.group(2).strip(), m.group(3).strip()


def queue_gap_briefs(unclaimed=None, data_dir=None, out_dir=None, qdir=None, landq=None, dry=False):
    """For each unclaimed open action with 'window verdict GAP on build N (<text>)', write one Neon fix brief."""
    cfg = _cfg(data_dir=data_dir, out_dir=out_dir, qdir=qdir, landq=landq)
    if unclaimed is None:
        unclaimed = find_unclaimed(data_dir=cfg["data"], out_dir=cfg["out"], qdir=cfg["qdir"], landq=cfg["landq"])
    texts = hold_guards._all_brief_texts(cfg["qdir"])
    pub_num, _ = landqueue.latest_published()
    base = f"{cfg['bp']}/trial-{pub_num}" if pub_num else "main"
    written = []
    for a in unclaimed:
        g = gap_info(a.get("status", ""))
        if not g:
            continue
        check_job, build_num, gap_text = g
        aid = a["id"]
        name = f"{aid.lower()}-gap"
        tag = f"gap-build={build_num}"
        # Idempotent per (action, build) across queued and started briefs
        dup = False
        for p, t in texts.items():
            if re.search(r"[/\\]8\d-", p):
                continue
            first = (t.splitlines() or [""])[0]
            if f"action={aid}" in first and (tag in first or f"name={name}" in first):
                dup = True
                break
        if dup:
            continue
        note_files = sorted(set(re.findall(r"`?((?:src|tests|tools)/[\w./-]+\.\w+)", a.get("notes", ""))))
        builder = hold_guards.choose_builder(note_files, default_builder=cfg["builder"])
        touches = ",".join(note_files[:8]) or "src"
        why_clean = " ".join(
            f"window check {check_job + ' ' if check_job else ''}on build {build_num} found a GAP: {gap_text[:120]}"
            .replace('"', "'").split()
        )
        locs = []
        if check_job:
            locs.append(f"`{cfg['runs']}/{check_job}-REPORT.md` on the job server")
            if cfg["pc2_reviews"]:
                locs.append(f"`{cfg['pc2_reviews']}/{check_job}-REPORT.md` on the second PC")
            locs.append(f"`{os.path.join(cfg['data'], 'collected', f'job{check_job}', f'{check_job}-REPORT.md')}` on the lead's PC")
        rep_line = (f"Read the {aid} section of the report ({', '.join(locs)}; the register row of {aid} quotes it too).\n"
                    if locs else f"Read the register row of {aid} for the full GAP details.\n")
        body = (
            f'<!-- queue: layer=feature builder={builder} name={name} action={aid} size=S why="{why_clean}" '
            f'touches={touches} base={base} {tag} -->\n'
            f'# {aid}: close the window-check GAP "{gap_text}"\n'
            f"The window check of build {build_num}{f' (job {check_job})' if check_job else ''} gave {aid} the verdict GAP: {gap_text}.\n"
            f"{rep_line}"
            "Reproduce it first as a test that fails, then fix it the way a designer would expect.\n"
            "One rule in one place; reuse the existing helpers; never weaken a test. Run tsc, your tests and the affected tests.\n"
            f"Hand-over: land-queue line `{aid} | {cfg['bp']}/{name} <sha> | ...`, five-part report with what you saw before and after.\n"
        )
        path = os.path.join(cfg["qdir"], f"10-{name}.md")
        print(f"find-work: queued GAP brief {name} ({builder}) for {aid} (build {build_num})")
        written.append(path)
        if not dry:
            os.makedirs(cfg["qdir"], exist_ok=True)
            with open(path, "w", encoding="utf-8", newline="\n") as fh:
                fh.write(body)
            texts[path] = body
    return written


def main():
    ap = argparse.ArgumentParser(description="Find unclaimed open actions and queue GAP fix briefs.")
    sub = ap.add_subparsers(dest="cmd", required=True)
    sp = sub.add_parser("sync")
    sp.add_argument("--dry-run", action="store_true")
    sub.add_parser("list")
    a = ap.parse_args()
    unclaimed = find_unclaimed()
    if a.cmd == "list":
        print(f"{len(unclaimed)} unclaimed open action(s)")
        for x in unclaimed:
            print(f"{x['id']}\t{x.get('status', '')}\t{x.get('request', '')}")
    elif a.cmd == "sync":
        written = queue_gap_briefs(unclaimed=unclaimed, dry=a.dry_run)
        if not written:
            print("find-work: nothing new")


if __name__ == "__main__":
    main()
