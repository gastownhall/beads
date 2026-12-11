#!/usr/bin/env python3
"""autostart_plan.py: evaluate all queued briefs in one pass per round for autostart.sh.
Computes open foundations, the dependency map, land-queue built branches, and live files/touches ONCE per round
instead of spawning Python per brief. Reuses stagerule, foundation.clash, and deps.waits."""
import glob, json, os, re, sys
from datetime import datetime

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import blconfig as C, stagerule, foundation, deps, landqueue

FIELD_RE = re.compile(r'(\w+)=("[^"]*"|\S+)')

def parse_header(line):
    return {m.group(1): m.group(2).strip('"') for m in FIELD_RE.finditer(line or "")}

def _sort_key(path, first_line):
    if "layer=foundation" in first_line: k = 0
    elif "layer=tooling" in first_line or "layer=check" in first_line: k = 1
    else: k = 2
    return (k, path)

def _norm_dir(p):
    return (p or "").strip().replace("\\", "/").rstrip("/").lower()

def _load_jobs(tsv_path, pc2=""):
    live_counts, live_names, live_keys, seen_names, busy_pc2 = {}, set(), set(), set(), set()
    for line in stagerule.read(tsv_path).splitlines():
        c = line.split("\t")
        if len(c) < 8: continue
        machine, builder, name, base, brief, status = (
            c[1].strip(), c[2].strip(), c[3].strip(), c[5].strip(), c[6].strip(), c[7].strip()
        )
        if status != "FAILED-TO-START":
            seen_names.add(name)
        if status in ("running", "started"):
            live_counts[builder] = live_counts.get(builder, 0) + 1
            if pc2 and (builder == pc2 or machine == pc2) and base:
                busy_pc2.add(_norm_dir(base))
            if not landqueue.is_check_job(name, brief):
                live_names.add(name)
                live_keys.add(f"{builder}-{name}")
    return live_counts, live_names, live_keys, seen_names, busy_pc2

def _load_livefiles(path, live_keys):
    out = []
    for line in stagerule.read(path).splitlines():
        n, _, f = line.partition(" ")
        if n in live_keys and f and not f.startswith("node_modules"):
            out.append((n, f))
    return out

def _load_started_touches(started_dir, live_names):
    out = []
    for f in glob.glob(os.path.join(started_dir, "*.md")):
        lines = stagerule.read(f).splitlines()
        h = parse_header(lines[0] if lines else "")
        n, t = h.get("name", ""), h.get("touches", "")
        if not n or n not in live_names or not t: continue
        for a in t.split(","):
            a = a.strip().rstrip("/")
            if a: out.append((n, a))
    return out

def _load_train_queue(lq_path):
    lines = stagerule.read(lq_path).splitlines()
    for i, l in enumerate(lines):
        if "TRAIN START" in l:
            return lines[i:]
    return []

def _is_generic_base(base):
    b = (base or "").strip()
    if not b: return True
    return bool(re.fullmatch(r"(?:origin/)?(?:main|master|HEAD)|(?:origin/)?(?:[^/]+/)?trial-\d+(?:-\d+)?", b))

def _find_built_branch(train_lines, action_id, branch_prefix):
    """Find the newest waiting, non-HOLD, non-comment, non-# KEPT train-queue branch that owns action_id."""
    br_re = re.compile(re.escape(branch_prefix) + r"/[A-Za-z0-9._/-]+")
    found = ""
    for l in train_lines:
        s = l.strip()
        if not s or s.startswith("#") or "# KEPT" in s or re.search(r"\bHOLD\b", s):
            continue
        m = br_re.search(s)
        if not m:
            continue
        # Only inspect the owned action header (before branch, or immediately after branch+sha before '|' or prose qualifiers)
        segs = s.split("|")
        br_seg = next((i for i, seg in enumerate(segs) if m.group(0) in seg), 0)
        head = " ".join(segs[:br_seg + 1]).replace(m.group(0), " ")
        head = re.split(r"\b(?:touches|after|behind|waits|supersedes|replaces|on top of)\b", head, maxsplit=1, flags=re.I)[0]
        if action_id in stagerule.action_ids(head):
            found = m.group(0)
    return found

def _clash_running(touches, livefiles, live_touches):
    want = [x.strip().rstrip("/") for x in (touches or "").split(",") if x.strip()]
    for n, f in livefiles:
        for w in want:
            if f.startswith(w): return f"{n} (changed {f})"
    for n, a in live_touches:
        for w in want:
            if a and (a.startswith(w) or w.startswith(a)): return f"{n} ({a})"
    return ""

def _rewrite_first_line(path, old, new):
    text = stagerule.read(path)
    lines = text.split("\n")
    if lines:
        lines[0] = lines[0].replace(old, new, 1)
    with open(path, "w", encoding="utf-8", newline="\n") as fh:
        fh.write("\n".join(lines))

def _rewrite_to_pc2(path, orig_builder, pc2, folder, name, base, branch_prefix, remote, pc2_label):
    text = stagerule.read(path)
    lines = text.split("\n")
    if not lines:
        return
    hdr = re.sub(r"\bbuilder=" + re.escape(orig_builder) + r"\b", f"builder={pc2}", lines[0], count=1)
    if re.search(r"\bwt=\S+", hdr):
        hdr = re.sub(r"\bwt=\S+", f"wt={folder}", hdr, count=1)
    else:
        hdr = hdr.replace(" -->", f" wt={folder} -->", 1) if " -->" in hdr else f"{hdr} wt={folder}"
    if not re.search(r"\bmodel=\S+", hdr):
        hdr = hdr.replace(" -->", " model=neon -->", 1) if " -->" in hdr else f"{hdr} model=neon"
    lines[0] = hdr
    has_note = any("folder note:" in l.lower() for l in lines[1:4])
    if not has_note:
        new_br = f"{branch_prefix}/{name}"
        is_sha = bool(re.fullmatch(r"[0-9a-f]{7,40}", base or ""))
        if not base or is_sha or base.startswith(f"{remote}/"):
            ref = base or "HEAD"
        else:
            ref = f"{remote}/{base}"
        note = (f"{pc2_label} folder note: in {folder} (node_modules is a JUNCTION: never delete it with /s or rm -rf) "
                f"run `git fetch {remote}` then `git checkout -f -B {new_br} {ref}` before starting; "
                f"check `git log -1` shows the base's commit. Push your branch to {remote} ({new_br}) when done.")
        lines.insert(1, note)
    with open(path, "w", encoding="utf-8", newline="\n") as fh:
        fh.write("\n".join(lines))

def _pick_pc2_folder(folders, busy_pc2, pinned_pc2):
    for f in folders:
        nf = _norm_dir(f)
        if nf not in busy_pc2 and nf not in pinned_pc2:
            return f
    for f in folders:
        if _norm_dir(f) not in busy_pc2:
            return f
    return ""

def _write_why(qdir, name, msg):
    with open(os.path.join(qdir, f".why-{name}"), "w", encoding="utf-8", newline="\n") as fh:
        fh.write(msg + "\n")

def plan(qdir, jobs_tsv, livefiles_path, max_slots, dry=False):
    # Load shared state ONCE per round
    issues_raw = json.loads(stagerule.read(os.path.join(C.DATA, "snapshot", "issues.json")) or "[]")
    own = stagerule.own_issues(issues_raw)
    _, actions, *_ = stagerule.parse_register()
    status_map = {x["id"]: x["status"] for x in actions}
    all_f = set(foundation.all_foundations(own))
    open_f = foundation.open_foundations(own, actions)
    fbriefs = foundation.scan_foundation_briefs(qdir, open_f)
    waits_map = deps.waits(issues_raw, own)
    train_lines = _load_train_queue(os.path.join(C.OUT, "land-queue.txt"))
    branch_prefix = os.environ.get("BL_BRANCH_PREFIX", C.BRANCH_PREFIX)
    pc2 = os.environ.get("BL_PC2_NAME") or C.PC2 or "pc2"
    pc2_label = os.environ.get("BL_PC2_LABEL") or pc2
    git_remote = os.environ.get("BL_GIT_REMOTE") or "origin"
    pc2_folders = [x.strip() for x in (os.environ.get("BL_PC2_BUILD_FOLDERS") or "").split() if x.strip()]

    live_counts, live_names, live_keys, seen_names, busy_pc2 = _load_jobs(jobs_tsv, pc2=pc2)
    livefiles = _load_livefiles(livefiles_path, live_keys)
    live_touches = _load_started_touches(os.path.join(qdir, "started"), live_names)
    for f in glob.glob(os.path.join(qdir, "started", "*.md")):
        lines = stagerule.read(f).splitlines()
        sh = parse_header(lines[0] if lines else "")
        sn, swt = sh.get("name", ""), sh.get("wt", "")
        if sn and swt and (sn in live_names or f"job{sn}" in live_names):
            busy_pc2.add(_norm_dir(swt))

    briefs = []
    pinned_pc2 = set()
    for p in glob.glob(os.path.join(qdir, "*.md")):
        if not os.path.isfile(p): continue
        lines = stagerule.read(p).splitlines()
        first = lines[0] if lines else ""
        bh = parse_header(first)
        if bh.get("builder") == pc2 and bh.get("wt"):
            pinned_pc2.add(_norm_dir(bh["wt"]))
        briefs.append((_sort_key(p, first), p, first))
    briefs.sort(key=lambda x: x[0])

    selected = []
    for _, path, first in briefs:
        h = parse_header(first)
        b = h.get("builder", "")
        if not b or b not in max_slots:
            print(f"autostart: {os.path.basename(path)}: no builder in its first line", file=sys.stderr)
            continue
        orig_b = b
        spill_folder = ""
        if live_counts.get(b, 0) >= max_slots[b]:
            if b in ("agys", "agy") and pc2 in max_slots and live_counts.get(pc2, 0) < max_slots[pc2] and pc2_folders:
                spill_folder = _pick_pc2_folder(pc2_folders, busy_pc2, pinned_pc2)
            if not spill_folder:
                continue
        name = h.get("name", "")
        act = h.get("action", "")
        base = h.get("base", "")
        wt = h.get("wt", "")
        model = h.get("model", "")
        layer = h.get("layer", "")
        if b == pc2 and wt and _norm_dir(wt) in busy_pc2:
            _write_why(qdir, name, f"autostart: {name} held: folder {wt} holds a running job")
            continue
        act_words = [w for w in act.replace("/", " ").split() if w]
        if not layer and any(a in all_f for a in act_words):
            layer = "foundation"

        # Foundation gate (single rule in foundation.clash)
        touches = h.get("touches", "")
        if (layer or "feature") == "feature" and open_f:
            fo = foundation.clash(touches, open_f, qdir, foundation_briefs=fbriefs)
            if fo:
                _write_why(qdir, name, f"autostart: {name} held: feature, its files meet open foundation work ({fo})")
                continue

        # Prerequisite gate (a fix on an existing branch, layer=fix: that branch already waits in the land queue; owner 10 Dec)
        new_base = ""
        if layer not in ("check", "fix"):
            pre = []
            for a in act_words:
                for p_act in deps.open_waits(a, waits_map, status_map):
                    if p_act not in pre: pre.append(p_act)
            if pre:
                left, built = [], ""
                for p_act in pre:
                    br = _find_built_branch(train_lines, p_act, branch_prefix)
                    if br: built = br
                    else: left.append(p_act)
                if not left and built and len(pre) == 1:
                    if base and _is_generic_base(base):
                        new_base = built
                if left:
                    _write_why(qdir, name, f"autostart: {name} held: waits for {' '.join(left)}")
                    continue

        # Conflict gate
        if not touches and layer != "check":
            _write_why(qdir, name, f"autostart: {name} held: no touches= in its first line")
            continue
        # overlap=ok (lead, 10 Dec): a small fix the lead lets run beside a long job on the same files; the merge resolves it
        if touches and h.get("overlap", "") != "ok":
            c = _clash_running(touches, livefiles, live_touches)
            if c:
                _write_why(qdir, name, f"autostart: {name} held: overlaps running {c}")
                continue

        why_path = os.path.join(qdir, f".why-{name}")
        if not dry and os.path.exists(why_path):
            try: os.remove(why_path)
            except OSError: pass

        # Only rewrite base, name or spilled builder on disk once all gates have passed (never while held by a later gate)
        if new_base:
            _rewrite_first_line(path, f"base={base}", f"base={new_base}")
            base = new_base

        target_b = pc2 if spill_folder else b
        if name in seen_names or (target_b == pc2 and f"job{name}" in seen_names):
            n2 = f"{name}-{datetime.now().strftime('%m%d%H%M')}"
            _rewrite_first_line(path, f"name={name} ", f"name={n2} ")
            name = n2

        if spill_folder:
            b = pc2
            wt = spill_folder
            model = model or "neon"
            if not dry:
                _rewrite_to_pc2(path, orig_b, pc2, spill_folder, name, base, branch_prefix, git_remote, pc2_label)
            print(f"autostart: moved {name} ({act}) from {orig_b} to {pc2} in {spill_folder} (slot full on {orig_b}, free on {pc2})",
                  file=sys.stderr)

        if not dry:
            live_counts[b] = live_counts.get(b, 0) + 1
            seen_names.add(name)
            if b == pc2 and wt:
                busy_pc2.add(_norm_dir(wt))
            for t in touches.split(","):
                t = t.strip().rstrip("/")
                if t: live_touches.append((name, t))

        clean_why = " ".join((h.get("why", "")).split())
        selected.append((path, b, name, act, base, wt, h.get("size", ""), clean_why, model, layer or "feature"))
    return selected

def main():
    qdir = sys.argv[1]
    jobs_tsv = sys.argv[2]
    livefiles_path = sys.argv[3]
    pc2 = os.environ.get("BL_PC2_NAME") or "pc2"
    max_slots = {
        "grok": int(os.environ.get("MAX_GROK") or 5),
        "astra": int(os.environ.get("MAX_ASTRA") or 3),
        "opus": int(os.environ.get("MAX_OPUS") or 3),
        "agy": int(os.environ.get("MAX_AGY") or 2),
        "agys": int(os.environ.get("MAX_AGYS") or 3),
        pc2: int(os.environ.get("MAX_PC2") or os.environ.get("MAX_WIN") or 1),
    }
    dry = bool(os.environ.get("DRY"))
    for row in plan(qdir, jobs_tsv, livefiles_path, max_slots, dry=dry):
        print("\x1f".join(row))

if __name__ == "__main__":
    main()
