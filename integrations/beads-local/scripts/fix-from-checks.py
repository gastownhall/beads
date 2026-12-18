#!/usr/bin/env python3
"""fix-from-checks.py: turn a finished review with HIGH or MEDIUM findings into a fix job by itself (owner 10 Dec: "improve
beads local to automatically tackle these jobs"; "use neon for these fixes").

Each sync round: for every review job (name rv-<job>) collected in the last BL_AUTOFIX_DAYS days whose report has a HIGH or
MEDIUM finding, and whose reviewed branch still waits in the land queue, write ONE fix brief 05-fix-<job>.md unless a brief
(queued, started or failed) already names that review. The builder is BL_FIX_BUILDER (default agys, Neon on the server);
a fix that touches the undo module (BL_FIX_OPUS_PATHS) goes to opus. The land-queue line of the branch is marked HOLD with the
reason, so the train does not merge it before the fix. Prints one line per brief written; --dry-run writes nothing.
"""
import os, re, sys, glob
from datetime import datetime, timedelta

DATA = os.environ.get("BL_DATA", ".")
Q = os.environ.get("BL_QUEUE") or os.path.join(DATA, "job-queue")
OUT = os.environ.get("BL_OUT") or os.path.dirname(Q)
LANDQ = os.environ.get("BL_LANDQ") or os.path.join(OUT, "land-queue.txt")
COLL = os.path.join(DATA, "collected")
DAYS = float(os.environ.get("BL_AUTOFIX_DAYS", "2"))
BUILDER = os.environ.get("BL_FIX_BUILDER", "agys")
OPUS_PATHS = [p for p in os.environ.get("BL_FIX_OPUS_PATHS", "src/editor/workspace/undoHistory,src/editor/workspace/sharing.ts,"
              "src/editor/workspace/narrow.ts,src/editor/workspace/scope.ts,src/editor/workspace/apply.ts,docs/UNDO-RULES.md").split(",") if p]
RUNS = os.environ.get("BL_SERVER_RUNS", "the job server runs folder")
DRY = "--dry-run" in sys.argv


def read(p):
    try:
        return open(p, encoding="utf-8").read()
    except OSError:
        return ""


def header(text):
    m = re.match(r"<!-- queue: (.*?) -->", text)
    if not m:
        return {}
    return {k: v.strip('"') for k, v in re.findall(r'(\w+)=("[^"]*"|\S+)', m[1])}


def all_briefs():
    out = []
    for d in (Q, os.path.join(Q, "started")):
        out += [p for p in glob.glob(os.path.join(d, "*")) if os.path.isfile(p) and re.search(r"\.md(\.|$)", p)]
    return out


def severities(report):
    """(high, medium) counts: headings or bold labels naming the severity."""
    hi = len(re.findall(r"(?im)^(?:#+\s*|\*\*)\s*HIGH\b", report))
    me = len(re.findall(r"(?im)^(?:#+\s*|\*\*)\s*MEDIUM\b", report))
    return hi, me


def choose_builder(files):
    return "opus" if any(fp.startswith(op) for fp in files for op in OPUS_PATHS) else BUILDER


def running_work_jobs():
    rows = [r.split("\t") for r in read(os.path.join(DATA, "jobs.tsv")).splitlines()]
    return [r for r in rows if len(r) >= 8 and r[7].strip() in ("started", "running")
            and not re.match(r"(?:[a-z]+-)?(?:rv2?|ts|jobts)-", r[3])]


def write_proof_fix(branch, action, trial, reason, files=None, log_path=""):
    """Queue one fix brief for a red proof on branch (reuses builder/opus/dedup rules)."""
    briefs = all_briefs()
    texts = {p: read(p) for p in briefs}
    busy = [r[3] for r in running_work_jobs() if r[4] == action or (len(r) > 5 and r[5] == branch)]
    if busy:
        print(f"fix-from-checks: proof fix for {branch} waits: {busy[0]} is running on {action}")
        return ""
    tag = f"fixes-proof={branch}@{trial}"
    if any(tag in t or (header(t).get("base") == branch and header(t).get("layer") == "fix" and trial in t)
           for p, t in texts.items() if not re.search(r"[/\\]8\d-", p)):
        print(f"fix-from-checks: proof fix already queued for {branch} on {trial}")
        return ""
    flist = sorted(set(f for f in (files or []) if f))
    builder = choose_builder(flist)
    touches = ",".join(flist[:12]) or "src"
    short = re.sub(r"[^A-Za-z0-9._-]", "-", branch.split("/")[-1])[:36]
    name = re.sub(r"[^A-Za-z0-9._-]", "-", f"fix-proof-{short}")[:48]
    why = f"medium proof red on {trial}: {reason[:120]}; written by fix-from-checks"
    log_note = f" Proof log: `{log_path}`." if log_path else ""
    body = (f'<!-- queue: layer=fix builder={builder} name={name} action={action} size=S why="{why}" touches={touches} '
            f'base={branch} overlap=ok {tag} -->\n'
            f"# Fix the red medium proof on {branch} ({action})\n"
            f"The medium proof of `{branch}` merged onto `{trial}` failed: {reason}.{log_note}\n"
            "Fix the failure in the one place that owns the rule (never weaken a test). Work on "
            f"{branch} itself (commit on top of it), run tsc and the affected tests, then medium on your tip. "
            "Hand-over: land-queue line for the new tip replacing the held line, and five-part report.\n")
    path = os.path.join(Q, f"05-{name}.md")
    print(f"fix-from-checks: {name} ({builder}) for {branch}: proof red on {trial}")
    if not DRY:
        os.makedirs(Q, exist_ok=True)
        open(path, "w", encoding="utf-8", newline="\n").write(body)
    return path


def main():
    if "--proof-fail" in sys.argv:
        import argparse
        ap = argparse.ArgumentParser()
        ap.add_argument("--proof-fail", action="store_true")
        ap.add_argument("--dry-run", action="store_true")
        ap.add_argument("--branch", required=True)
        ap.add_argument("--action", required=True)
        ap.add_argument("--trial", required=True)
        ap.add_argument("--reason", required=True)
        ap.add_argument("--files", default="")
        ap.add_argument("--log", default="")
        a = ap.parse_args()
        write_proof_fix(a.branch, a.action, a.trial, a.reason,
                        files=[x.strip() for x in a.files.split(",") if x.strip()], log_path=a.log)
        return
    cutoff = datetime.now() - timedelta(days=DAYS)
    briefs = all_briefs()
    texts = {p: read(p) for p in briefs}
    land = read(LANDQ)
    running = running_work_jobs()
    wrote = 0
    for row in read(os.path.join(COLL, "index.tsv")).splitlines():
        f = row.split("\t")
        if len(f) < 3 or not f[2].startswith("exit 0"):
            continue
        try:
            when = datetime.strptime(f[0].strip(), "%Y-%m-%d %H:%M")
        except ValueError:
            continue
        job = f[1].strip()
        m = re.match(r"(?:grok-|astra-|agys-|agy-)?rv2?-(.+)$", job)
        if when < cutoff or not m:
            continue
        src = m[1]
        rbrief = next((p for p in briefs if re.search(r"(^|[/\\])8\d-rv2?-" + re.escape(src) + r"\.md", p)), None)
        h = header(texts.get(rbrief, "")) if rbrief else {}
        branch, action = h.get("base", ""), h.get("action", "")
        if not branch or not action:
            continue
        report = "".join(read(p) for p in glob.glob(os.path.join(COLL, job, "*.md")))
        hi, me = severities(report)
        if hi + me == 0:
            # a clean review lifts a hold that waited only for it (owner 10 Dec: nothing built waits on the lead's reading)
            if len(report) > 200 and not DRY:
                stamp = datetime.now().strftime("%d %b %H:%M").lstrip("0")
                new, lifted = [], False
                for l in land.splitlines():
                    if (l.startswith("HOLD ") and re.search(r"(?<![\w/-])" + re.escape(branch) + r"(?![\w/-])", l)
                            and l.rstrip().endswith("queued at collection, awaiting review")):
                        l = l[5:] + f" | auto {stamp}: review {job} clean, hold lifted"; lifted = True
                    new.append(l)
                if lifted:
                    land = "\n".join(new) + ("\n" if land.endswith("\n") else "")
                    open(LANDQ, "w", encoding="utf-8", newline="").write(land)
                    print(f"fix-from-checks: {branch}: review clean, hold lifted")
            continue
        # a running work job on the same action or branch: no second writer; wait for it to end (Fable, 10 Dec)
        busy = [r[3] for r in running if r[4] == action or (len(r) > 5 and r[5] == branch)]
        if busy:
            print(f"fix-from-checks: {job} waits: {busy[0]} is running on {action}")
            continue
        # the reviewed branch must still wait in the land queue (otherwise it was replaced or dropped)
        lines = [l for l in land.splitlines() if re.search(r"(?<![\w/-])" + re.escape(branch) + r"(?![\w/-])", l)]
        if not lines:
            continue
        # one fix per review: any non-review brief that already names the review (the lead's or ours)
        names = (job, f"rv-{src}.md", f"rv2-{src}.md", f"fixes-review={job}")
        if any(any(n in t for n in names) for p, t in texts.items() if not re.search(r"[/\\]8\d-", p)):
            continue
        # or a work brief on that very branch written after the review ended (the lead already queued its fix)
        if any(header(t).get("base") == branch and header(t).get("layer") != "check"
               and datetime.fromtimestamp(os.path.getmtime(p)) >= when - timedelta(minutes=30)
               for p, t in texts.items() if os.path.exists(p)):
            continue
        files = sorted(set(re.findall(r"`?((?:src|tests|tools|docs)/[\w./-]+\.\w+)", report)))
        builder = choose_builder(files)
        touches = ",".join(files[:12]) or "src"
        name = re.sub(r"[^A-Za-z0-9._-]", "-", f"fix-{src}")[:48]
        why = f"review {job}: {hi} HIGH, {me} MEDIUM; written by fix-from-checks"
        body = (f'<!-- queue: layer=fix builder={builder} name={name} action={action} size=S why="{why}" touches={touches} '
                f'base={branch} overlap=ok fixes-review={job} -->\n'
                f"# Fix the review findings on {branch} ({action})\n"
                f"The review `{job}` found {hi} HIGH and {me} MEDIUM. Read it: `{RUNS}/{job}.md` on the job server, or "
                f"`{os.path.join(COLL, job)}` on the lead's PC.\n"
                "For each HIGH and MEDIUM: write the failing test first (the review gives the case), then the smallest fix in the one "
                "place that owns the rule; never a second copy of a rule, never a weakened test. LOW findings: fix if cheap, else list them.\n"
                f"Work on {branch} itself (commit on top of it). Run tsc, the tests of the files you change and the affected tests; "
                "medium on your tip if the branch changes behaviour. Then the hand-over in BRIEF-COMMON: a land-queue line for the new "
                "tip that replaces the held line, and the five-part report.\n")
        path = os.path.join(Q, f"05-{name}.md")
        print(f"fix-from-checks: {name} ({builder}) for {branch}: {hi} HIGH, {me} MEDIUM")
        wrote += 1
        if DRY:
            continue
        open(path, "w", encoding="utf-8", newline="\n").write(body)
        texts[path] = body
        stamp = datetime.now().strftime("%d %b %H:%M").lstrip("0")
        new = []
        for l in land.splitlines():
            if l in lines and not l.lstrip().startswith(("#",)):
                core = l[5:] if l.startswith("HOLD ") else l
                l = f"HOLD {core} | auto {stamp}: review {hi} HIGH {me} MEDIUM; fix job {name} queued ({builder})"
            new.append(l)
        land = "\n".join(new) + ("\n" if land.endswith("\n") else "")
        open(LANDQ, "w", encoding="utf-8", newline="").write(land)
    if not wrote:
        print("fix-from-checks: nothing new")


if __name__ == "__main__":
    main()
