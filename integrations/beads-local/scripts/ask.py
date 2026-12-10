#!/usr/bin/env python3
"""ask.py: put a question for the owner on the status page. Every question the lead or a job has for the owner goes
through this, never only into a chat. Appends the next "## Q<n>" block to the questions file (BL_QUESTIONS_FILE, default
$BL_HOME/OWNER-QUESTIONS.md) and redraws the page (pages/actions-map.py).
usage: python ask.py ACTION "question" "option 1 | option 2 | ..." [default-number] ["blocks"] ["why it matters"]"""
import io, os, re, subprocess, sys, datetime
HERE = os.path.dirname(os.path.abspath(__file__)); sys.path.insert(0, HERE)
import blconfig as C
QF = os.environ.get("BL_QUESTIONS_FILE") or os.path.join(C.HOME, "OWNER-QUESTIONS.md")

def main(a):
    if len(a) < 3: print(__doc__); return 2
    action, question, options = a[0], a[1], a[2]
    default, blocks, why = (a[3:] + ["", "", ""])[:3]
    if not re.fullmatch(re.escape(C.PREFIX) + r"\d+", action): print(f"ask: ACTION must look like {C.PREFIX}123"); return 2
    try: s = io.open(QF, encoding="utf-8", errors="replace", newline="").read()
    except OSError: s = "# Questions for the owner\n"
    nl = "\r\n" if "\r\n" in s else "\n"
    if re.search(r"- question: " + re.escape(question.strip()) + r"\s*$", s, re.M): print("ask: already asked"); return 0
    n = max([int(x) for x in re.findall(r"^## Q(\d+)", s, re.M)] or [0]) + 1
    day = datetime.date.today(); asked = f"{day.day} {day.strftime('%b %Y')}"
    lines = [f"## Q{n}", f"- asked: {asked}", "- status: open", f"- action: {action}", f"- question: {question.strip()}",
             f"- options: {options.strip()}"] + ([f"- default: {default}"] if default else []) + \
            ([f"- blocks: {blocks}"] if blocks else []) + ([f"- why it matters: {why}"] if why else [])
    io.open(QF, "w", encoding="utf-8", newline="").write(s.rstrip("\r\n") + nl + nl + nl.join(lines) + nl)
    subprocess.run([sys.executable, os.path.join(C.ROOT, "pages", "actions-map.py")], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    print(f"ask: Q{n} is on the page"); return 0

if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
