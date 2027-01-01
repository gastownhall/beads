#!/usr/bin/env python
"""test_answers.py: self-test of apply-answers.py and the default-option rule on made-up questions; plain asserts.
Run: python scripts/test_answers.py (no settings needed: it pins its own)"""
import importlib.util, json, os, shutil, sys, tempfile
HERE = os.path.dirname(os.path.abspath(__file__)); sys.path.insert(0, HERE)
_t0 = tempfile.mkdtemp(prefix="bl-test-answers-")
os.environ.update(BL_CONFIG=os.path.join(_t0, "no-config"), BL_HOME=_t0, BL_DATA=os.path.join(_t0, "data"))
import answers_common as C

# default marker
assert C.parse_options("A | B | C") == (["A", "B", "C"], None), "no mark, no default"
assert C.parse_options("A | B (lead's default) | C") == (["A", "B", "C"], 1)
assert C.parse_options("A | B", "2") == (["A", "B"], 1)
assert C.parse_options("A | B", "7") == (["A", "B"], None), "out of range ignored"

tmp = tempfile.mkdtemp()
qf = os.path.join(tmp, "q.md"); ad = os.path.join(tmp, "answers")
os.environ.update(BL_QUESTIONS_FILE=qf, BL_ANSWERS_DIR=ad, BL_ANSWERS_NEW=os.path.join(tmp, "new.txt"))
spec = importlib.util.spec_from_file_location("aa", os.path.join(HERE, "apply-answers.py")); A = importlib.util.module_from_spec(spec); spec.loader.exec_module(A)
SRC = ("# Q\r\n\r\n## Q90\r\n- asked: 7 Dec 2026\r\n- status: open\r\n- question: Pick one?\r\n- options: Red | Blue\r\n\r\n"
       "## Q91\r\n- status: answered\r\n- question: Old?\r\n- answered: 6 Dec 2026\r\n- answer: Yes.\r\n")
open(qf, "wb").write(SRC.encode())
def drop(name, rec):
    os.makedirs(ad, exist_ok=True); json.dump(rec, open(os.path.join(ad, name), "w"))
drop("1.json", dict(id="Q90", option=2, option_text="Blue", words="  blue,  please ", at="2026-12-07 14:05"))
drop("2.json", dict(id="Q91", option=1, option_text="x", words="", at="2026-12-07 14:05"))
drop("3.json", dict(id="Q99", option=1, option_text="x", words="", at="2026-12-07 14:05"))
A.main()
out = open(qf, "rb").read().decode()
assert "\n" not in out.replace("\r\n", ""), "CRLF kept, no bare LF"
assert '- status: answered\r\n- question: Pick one?' in out
assert '- answered: 7 Dec 2026\r\n- answer: Owner, on the page, 7 Dec 2026 14:05: option 2 "Blue"; his words: "blue, please"\r\n' in out, out
assert out.endswith("- answered: 6 Dec 2026\r\n- answer: Yes.\r\n"), "answered question untouched"
assert sorted(os.listdir(os.path.join(ad, "done"))) == ["1.json"]
assert sorted(os.listdir(os.path.join(ad, "refused"))) == ["2.json", "2.json.reason", "3.json", "3.json.reason"]
assert "not a question" in open(os.path.join(ad, "refused", "3.json.reason")).read()
assert open(os.path.join(tmp, "new.txt")).read().split("\t")[1] == "Q90"
assert C.open_question("Q90") is None
# idempotent: running again changes nothing; the same answer dropped again is refused
A.main(); assert open(qf, "rb").read().decode() == out
drop("4.json", dict(id="Q90", option=1, option_text="Red", words="", at="2026-12-07 15:00"))
A.main(); assert open(qf, "rb").read().decode() == out and "4.json" in os.listdir(os.path.join(ad, "refused"))
shutil.rmtree(tmp)
print("test_answers: all passed")
