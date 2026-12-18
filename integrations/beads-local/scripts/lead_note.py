#!/usr/bin/env python3
"""lead_note.py: the lead's one command for a decision (called by scripts/lead-note.sh A<n> "text").
Appends a dated note to the action's row in the register (refusing newlines/control chars via stagerule.check_register_cell),
adds the same text as a comment on the action's own tracker issue (resolved via snapshot/issues.json), then redraws the page."""
import json, os, re, subprocess, sys
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import blconfig as C, stagerule

def append_register_note(aid, text, register_path=None, date_str=None):
    """Append dated note to aid's row in the register. Raises ValueError on bad cell or missing row."""
    stagerule.check_register_cell(text, "note")
    note = text.strip()
    if not note:
        raise ValueError("note text is empty")
    reg = register_path or C.REGISTER
    raw = stagerule.read(reg)
    if not raw:
        raise ValueError(f"register not found or empty: {reg}")
    stamp = date_str or datetime.now().strftime("%d %b").lstrip("0")
    dated = f"{stamp}: {note}"
    pat = re.compile(r"^\|\s*" + re.escape(aid) + r"\s*\|")
    lines = raw.split("\n")
    found = False
    for idx, line in enumerate(lines):
        if not pat.match(line):
            continue
        body = line.strip()
        has_lead = body.startswith("|")
        has_trail = body.endswith("|")
        inner = body[1:] if has_lead else body
        inner = inner[:-1] if has_trail else inner
        parts = [p.strip() for p in inner.split("|")]
        if len(parts) < 7:
            raise ValueError(f"{aid}: register row has {len(parts)} fields, expected at least 7")
        existing = " | ".join(parts[6:]).strip()
        new_notes = f"{existing}; {dated}" if existing else dated
        stagerule.check_register_cell(new_notes, "notes")
        cells = parts[:6] + [new_notes]
        lines[idx] = "| " + " | ".join(cells) + " |"
        found = True
        break
    if not found:
        raise ValueError(f"{aid}: not found in register {reg}")
    tmp = f"{reg}.tmp.{os.getpid()}"
    with open(tmp, "w", encoding="utf-8", newline="\n") as fh:
        fh.write("\n".join(lines))
    os.replace(tmp, reg)
    return dated

def resolve_issue_id(aid, snapshot_path=None):
    snap = snapshot_path or os.path.join(C.DATA, "snapshot", "issues.json")
    issues = json.loads(stagerule.read(snap) or "[]")
    own = stagerule.own_issues(issues).get(aid)
    return own["id"] if own else ""

def add_tracker_comment(issue_id, text):
    env = dict(os.environ)
    if not env.get("BEADS_ACTOR"):
        env["BEADS_ACTOR"] = "lead"
    r = subprocess.run([C.BASH, C.BD, "comments", "add", issue_id, text],
                       capture_output=True, text=True, encoding="utf-8", env=env)
    if r.returncode:
        raise RuntimeError(f"bd comments add {issue_id} failed: {(r.stderr or r.stdout).strip()[:300]}")
    return r.stdout

def redraw_page():
    page_script = os.path.join(C.ROOT, "pages", "actions-map.py")
    if not os.path.exists(page_script):
        return ""
    r = subprocess.run([sys.executable, page_script], capture_output=True, text=True, encoding="utf-8")
    if r.returncode:
        raise RuntimeError(f"actions-map.py failed: {(r.stderr or r.stdout).strip()[:300]}")
    return (r.stdout or "").strip().splitlines()[-1] if (r.stdout or "").strip() else ""

def main(argv=None):
    args = sys.argv[1:] if argv is None else list(argv)
    if len(args) < 2:
        sys.exit("Usage: lead-note.sh A<n> \"text\"")
    aid = args[0].strip()
    text = " ".join(args[1:])
    try:
        dated = append_register_note(aid, text)
    except ValueError as exc:
        sys.exit(f"lead-note: REFUSED: {exc}")
    iid = resolve_issue_id(aid)
    if iid:
        try:
            add_tracker_comment(iid, text.strip())
        except RuntimeError as exc:
            sys.exit(f"lead-note: register updated ({dated}), but {exc}")
    else:
        print(f"lead-note: warning: {aid} has no issue in tracker snapshot; register updated only", file=sys.stderr)
    try:
        page_msg = redraw_page()
    except RuntimeError as exc:
        sys.exit(f"lead-note: register+tracker updated ({dated}), but {exc}")
    print(f"lead-note: {aid} ({iid or 'no-issue'}) updated: {dated}" + (f" | {page_msg}" if page_msg else ""))

if __name__ == "__main__":
    main()
