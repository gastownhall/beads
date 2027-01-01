"""brief-from-row.py A<n> "<extra lead instructions>" > brief.md: a job brief built from the action's register row (request,
status, owner, notes) plus the standing rules, so many jobs can start at once."""
import sys, re, os
sys.stdout.reconfigure(encoding="utf-8", errors="replace")   # 9 Dec: a stray Windows byte broke the Grok prompt
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__))); import blconfig as C   # settings: BL_PRIVATE_NAMES, BL_BRIEF_RULES, BL_HOME
CLIENT = re.compile(os.environ.get("BL_PRIVATE_NAMES", r"(?!x)x"), re.I)   # names that must never reach an outside builder
HOME = C.HOME   # folder holding ACTION-REGISTER.md
aid, extra = sys.argv[1], sys.argv[2] if len(sys.argv) > 2 else ""
row = next(l for l in open(os.path.join(HOME, "ACTION-REGISTER.md"), encoding="utf-8", errors="replace") if l.startswith(f"| {aid} "))
c = [CLIENT.sub("the client", x.strip()) for x in row.split("|")]
print(f"# {aid}: {c[3][:160]}\n")
print(f"Owner's request (register): {c[3]}\n\nStatus now: {c[4]}\n\nWho/notes: {c[5]} | {c[7] if len(c) > 7 else ''}\n")
print(f"Lead's instructions: {extra}\n" if extra else "")
# the rules file may write {action_lower} where the action key goes in lower case (e.g. a branch name)
print(open(os.environ.get("BL_BRIEF_RULES", os.path.join(HOME, "BRIEF-RULES.md")), encoding="utf-8").read().rstrip("\n").replace("{action_lower}", aid.lower()) if os.path.exists(os.environ.get("BL_BRIEF_RULES", os.path.join(HOME, "BRIEF-RULES.md"))) else "Follow the standing brief rules; push a branch for this action only; report cause, change, files, verdict and sha.")
