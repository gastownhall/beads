#!/usr/bin/env python3
"""apply-answers.py: writes answers sent from the status page into the questions file (BL_QUESTIONS_FILE). Run by sync.sh.

For each inbox/answers/*.json (from answer-listener.py): the open question block gets '- status: answered',
'- answered: <date>' and '- answer: Owner, on the page, ...'; the JSON moves to done/ and one line goes to
answers-new.txt for the lead. Unknown ids and already answered questions are never changed: the JSON moves to
refused/ with a .reason file. Keeps the file's line endings. Safe to run again.
"""
import json, os, re, sys
from datetime import datetime
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import answers_common as C

def apply_one(text, rec):
    """text with LF endings -> (new text, None) or (text, reason)."""
    qid = rec.get("id")
    for i, s, e, f in C.blocks(text):
        if i != qid: continue
        if (f.get("status") or "open").strip().lower() == "answered": return text, f"{qid} is already answered; left as it is"
        at = datetime.strptime(rec["at"], "%Y-%m-%d %H:%M")
        day = f"{at.day} {at:%b %Y}"
        parts = []
        if rec.get("option"): parts.append(f'option {rec["option"]} "{rec.get("option_text", "")}"')
        if (rec.get("words") or "").strip(): parts.append(f'his words: "{" ".join(rec["words"].split())}"')
        ans = f"Owner, on the page, {day} {at:%H:%M}: " + "; ".join(parts)
        lines = text[s:e].split("\n")
        keep, had_status = [], False
        for l in lines:
            if re.match(r"^\s*[-*]\s*(answered|answer)\s*:", l, re.I): continue
            if re.match(r"^\s*[-*]\s*status\s*:", l, re.I): l = "- status: answered"; had_status = True
            keep.append(l)
        if not had_status: keep.insert(1, "- status: answered")
        tail = []
        while keep and not keep[-1].strip(): tail.append(keep.pop())
        keep += [f"- answered: {day}", f"- answer: {ans}"] + tail
        return text[:s] + "\n".join(keep) + text[e:], None
    return text, f"{qid} is not a question in the file"

def main():
    d = C.answers_dir(); qf = C.questions_file()
    names = sorted(n for n in os.listdir(d) if n.endswith(".json")) if os.path.isdir(d) else []
    if not names: print("answers: none waiting"); return
    raw = C.read_text(qf); nl = "\r\n" if "\r\n" in raw else "\n"; text = raw.replace("\r\n", "\n")
    done = refused = 0; new = []
    for n in names:
        p = os.path.join(d, n)
        try:
            with open(p, encoding="utf-8") as fh: rec = json.load(fh)
            text2, why = apply_one(text, rec)
        except (ValueError, KeyError, TypeError) as ex: rec, text2, why = {}, text, f"unreadable answer file: {ex}"
        sub = "refused" if why else "done"; os.makedirs(os.path.join(d, sub), exist_ok=True)
        if why:
            with open(os.path.join(d, sub, n + ".reason"), "w", encoding="utf-8") as fh: fh.write(why + "\n")
            refused += 1
        else:
            text = text2; done += 1
            new.append(f'{rec["at"]}\t{rec["id"]}\toption {rec.get("option") or "-"}\t{" ".join((rec.get("words") or "").split())}')
        if not why:   # the questions file is written before the answer leaves the inbox
            with open(qf, "wb") as fh: fh.write(text.replace("\n", nl).encode("utf-8"))
            with open(os.environ.get("BL_ANSWERS_NEW") or os.path.join(C.DATA, "answers-new.txt"), "a", encoding="utf-8") as fh: fh.write(new[-1] + "\n")
        os.replace(p, os.path.join(d, sub, n))
    print(f"answers: {done} applied, {refused} refused")

if __name__ == "__main__":
    main()
