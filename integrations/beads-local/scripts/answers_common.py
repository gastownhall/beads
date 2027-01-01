"""answers_common.py: shared by pages/actions-map.py, answer-listener.py and apply-answers.py (answers given on the status page).

Settings: BL_ANSWER_PORT (default 8765), BL_QUESTIONS_FILE (default $BL_HOME/OWNER-QUESTIONS.md),
BL_ANSWERS_DIR (default $BL_DATA/inbox/answers).
Question format (OWNER-QUESTIONS.md): blocks '## Q<n>' with '- field: value' lines. The default option is marked
either inside the options line, 'Option text (lead's default)', or by a line '- default: <n>' (1-based). No mark: no default.
"""
import os, re

import sys
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import blconfig as _C
PORT = int(os.environ.get("BL_ANSWER_PORT") or 8765)   # the answer listener's port on 127.0.0.1; the page reads it from the HTML
DATA = _C.DATA; HOME = _C.HOME
DEFMARK = re.compile(r"\s*\((?:the )?lead'?s default\)\s*", re.I)

def questions_file(): return os.environ.get("BL_QUESTIONS_FILE") or os.path.join(HOME, "OWNER-QUESTIONS.md")
def answers_dir(): return os.environ.get("BL_ANSWERS_DIR") or os.path.join(DATA, "inbox", "answers")

def parse_options(options_line, default_line=""):
    """-> (options without the marker, 0-based default index or None)."""
    opts, dflt = [], None
    for i, o in enumerate(x.strip() for x in (options_line or "").split(" | ") if x.strip()):
        if DEFMARK.search(o):
            o = DEFMARK.sub(" ", o).strip()
            if dflt is None: dflt = len(opts)
        opts.append(o)
    m = re.match(r"\s*(\d+)\s*$", default_line or "")
    if m and 1 <= int(m[1]) <= len(opts): dflt = int(m[1]) - 1
    return opts, dflt

def blocks(text):
    """-> list of (id, start, end, fields) over the text; fields maps lower-case field name -> value."""
    out = []
    for m in re.finditer(r"^## (Q\d+)[^\n]*\n(.*?)(?=^## |\Z)", text, re.M | re.S):
        f = {}
        for l in m[2].split("\n"):
            fm = re.match(r"^\s*[-*]\s*([A-Za-z][A-Za-z ]{0,30}?)\s*:\s*(.*?)\s*$", l)
            if fm: f.setdefault(fm[1].strip().lower(), fm[2])
        out.append((m[1], m.start(), m.end(), f))
    return out

def read_text(path):
    try:
        with open(path, "rb") as fh: return fh.read().decode("utf-8")
    except FileNotFoundError: return ""

def open_question(qid, text=None):
    """-> fields of the open question qid, or None (unknown id or not open)."""
    for i, s, e, f in blocks(read_text(questions_file()) if text is None else text.replace("\r\n", "\n")):
        if i == qid: return f if (f.get("status") or "open").strip().lower() != "answered" else None
    return None
