"""reassess.py: carry out the owner's "Ask for a reassessment" requests from the actions page (owner 9 Dec).

Each request (inbox/reassess/<stamp>-<id>.json, written by answer-listener.py) is worked on this PC, where Beads Local
runs (owner 9 Dec: "reassessment runs on the same machine that beads local works on"):
  1. gather the latest facts for the action: its register row, its jobs (jobs.tsv) and their reports, the land queue
     (waiting and merged), the build plan line and the last published build;
  2. ask the local Claude CLI (BL_REASSESS_MODEL, default sonnet) for the true status and a short dated update;
  3. write the status into the register's Status column and add the update as a dated entry at the end of its notes;
  4. move the request to inbox/reassess/done/ with the answer, so the page shows it as done.
Run by sync.sh every cycle; at most BL_REASSESS_MAX (3) requests per run. A request that fails stays for the next run
(after 3 failures it moves to done/ with the error, so it never blocks the queue).
"""
import glob, json, os, re, shutil, subprocess, sys
from datetime import datetime
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import blconfig as C, stagerule

INBOX = os.path.join(C.DATA, "inbox", "reassess"); DONE = os.path.join(INBOX, "done")
REG = C.REGISTER
CLAUDE = os.environ.get("BL_CLAUDE") or shutil.which("claude") or os.path.expanduser("~/.local/bin/claude")
MODEL = os.environ.get("BL_REASSESS_MODEL", "sonnet"); MAXN = int(os.environ.get("BL_REASSESS_MAX", "3"))

def tail(path, n=4000):
    try: t = open(path, encoding="utf-8", errors="replace").read(); return t[-n:]
    except OSError: return ""

def facts(aid):
    reg = stagerule.read(REG); row = next((l for l in reg.split("\n") if re.match(r"^\|\s*" + aid + r"\s*\|", l)), "")
    c = [x.strip() for x in row.split("|")]
    out = [f"Register row ({aid}):", f"  request: {c[3] if len(c) > 3 else ''}", f"  status now: {c[4] if len(c) > 4 else ''}",
           f"  who: {c[5] if len(c) > 5 else ''}", f"  target: {c[6] if len(c) > 6 else ''}",
           f"  notes (last part): {(c[7] if len(c) > 7 else '')[-3000:]}"]
    jobs = [l for l in open(os.path.join(C.DATA, "jobs.tsv"), encoding="utf-8", errors="replace").read().splitlines()
            if len(l.split("\t")) > 4 and l.split("\t")[4] == aid]
    out.append(f"Jobs filed under {aid} (start, machine, kind, name, action, ..., state), newest last:")
    out += ["  " + " | ".join(l.split("\t")) for l in jobs[-10:]] or ["  none"]
    for l in jobs[-3:]:
        k, n = l.split("\t")[2], l.split("\t")[3]
        for d in (f"{k}-{n}", n):
            rep = sorted(glob.glob(os.path.join(C.DATA, "collected", d, "*.md")))
            if rep: out.append(f"Report of job {d} (end):\n" + tail(rep[-1], 2500)); break
    for name, f in (("waiting to merge", "land-queue.txt"), ("merged", "land-queue-done.txt")):
        p = os.path.join(C.HOME, "out", f)
        ls = [l for l in tail(p, 200000).splitlines() if re.search(r"\b" + aid + r"\b", l)]
        out.append(f"Land queue, {name}:"); out += ["  " + l[:300] for l in ls[-5:]] or ["  none"]
    plan = [l for l in tail(os.path.join(C.DATA, "build-plan.txt"), 20000).splitlines() if re.search(r"\b" + aid + r"\b", l)]
    out.append("Build plan line: " + (plan[0][:200] if plan else "not in the plan"))
    t = tail(os.path.join(C.HOME, "TAKEOVER.md"), 10 ** 7)
    pub = max([int(x) for x in re.findall(r"[Pp]ublished build (\d+)|PUBLISHED build (\d+)", t) for x in x if x] or [0])
    out.append(f"Last published build: {pub or 'unknown'} (builds after it are candidates: cut or being proved, not in the owner's hands)")
    # merged or not is a git fact, never a guess: which build candidates (claude/trial-N) already contain each branch tip
    repo = os.environ.get("BL_BUILD_REPO") or os.environ.get("AGY_REPO_PATH") or os.path.join(C.HOME, "out", "merge-c3d-20261116")
    seen = []
    for x in reversed(re.findall(r"(?<![0-9a-zA-Z])[0-9a-f]{7,40}(?![0-9a-zA-Z])", chr(10).join(out))):   # newest mentions first
        if x not in seen and subprocess.run(["git", "-C", repo, "cat-file", "-e", x + "^{commit}"], capture_output=True).returncode == 0: seen.append(x)
    for sha in seen[:15]:
        r = subprocess.run(["git", "-C", repo, "branch", "-a", "--contains", sha, "--list", "*trial-*"], capture_output=True, text=True)
        if r.returncode == 0:
            tr = sorted({int(m) for m in re.findall(r"(?:^|[\s/])trial-(\d+)\s*$", r.stdout, re.M)})   # claude/trial-N only, not agy-trial-1
            out.append(f"Commit {sha}: " + (f"contained in build candidate(s) {', '.join(map(str, tr))}" if tr else "in no build candidate yet (not merged)"))
    return "\n".join(out), row

PROMPT = """You keep an action register true. The owner says the card for {aid} looks old, outdated or wrong{why}.
From the facts below ONLY, work out where {aid} really stands now. Do not guess beyond them; if the facts conflict or
are missing, say what is unknown.

Answer with ONE JSON object and nothing else:
{{"status": "<the new Status cell: start with one of: Not started / Designed / Building / Built, waiting to merge / In build N, not published / Done (published in build N) / Waiting on owner; then a short bracket with the key fact (branch@sha, job, what is left)>",
  "entry": "<2-4 plain sentences: what has happened since the last note, what is left, what happens next and who does it>"}}

FACTS
{facts}
"""

def ask(aid, words, f):
    why = f" (the owner's words: \"{words}\")" if words else ""
    r = subprocess.run([CLAUDE, "-p", "--model", MODEL, "--output-format", "text"], input=PROMPT.format(aid=aid, why=why, facts=f),
                       capture_output=True, text=True, encoding="utf-8", timeout=300)
    m = re.search(r"\{.*\}", r.stdout, re.S)
    if not m: raise RuntimeError(f"no JSON in the answer (rc {r.returncode}): {r.stdout[-300:]} {r.stderr[-300:]}")
    d = json.loads(m[0]); assert d.get("status") and d.get("entry"); return d

def write_register(aid, d, words):
    with open(REG, "rb") as fh: rb = fh.read()
    crlf = b"\r\n" in rb; text = stagerule.read(REG); out = []; hit = False
    stamp = datetime.now().strftime("%d %b %H:%M").lstrip("0")
    for line in text.split("\n"):
        c = line.split("|")
        if len(c) >= 9 and c[1].strip() == aid and not hit:
            clean = lambda s, lbl: stagerule.check_register_cell(s, f"{aid} {lbl}").replace("|", "/").strip()
            c[4] = " " + clean(d["status"], "status") + " "
            who = f" (owner: \"{clean(words, 'words')}\")" if words else ""
            c[7] = c[7].rstrip() + f" **{stamp}:** reassessed on the owner's request{who}: {clean(d['entry'], 'entry')} "
            line = "|".join(c); hit = True
        out.append(line)
    if not hit: raise RuntimeError(f"{aid} not found in the register")
    data = "\n".join(out); data = data.replace("\n", "\r\n") if crlf else data
    tmp = REG + ".reassess.tmp"
    with open(tmp, "w", encoding="utf-8", newline="") as fh: fh.write(data)
    os.replace(tmp, REG)

def main():
    os.makedirs(DONE, exist_ok=True); n = 0
    for p in sorted(glob.glob(os.path.join(INBOX, "*.json")))[:MAXN]:
        try: req = json.load(open(p, encoding="utf-8"))
        except (OSError, ValueError): continue
        aid = req.get("id", ""); words = req.get("words", "")
        try:
            f, _ = facts(aid); d = ask(aid, words, f); write_register(aid, d, words)
            req.update(done=datetime.now().strftime("%Y-%m-%d %H:%M"), status=d["status"], entry=d["entry"])
            print(f"reassess: {aid}: {d['status'][:120]}"); n += 1
        except Exception as e:
            req["tries"] = req.get("tries", 0) + 1; req["error"] = str(e)[:500]
            print(f"reassess: {aid}: failed ({req['tries']}): {str(e)[:160]}")
            if req["tries"] < 3:
                json.dump(req, open(p, "w", encoding="utf-8")); continue
        json.dump(req, open(os.path.join(DONE, os.path.basename(p)), "w", encoding="utf-8")); os.remove(p)
    if n: print(f"reassess: {n} card(s) updated")

if __name__ == "__main__":
    main()
