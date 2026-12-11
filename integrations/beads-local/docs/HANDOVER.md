# Hand-over rules (for every session and every job)

These are the rules the flow assumes. Put them (or a pointer to this file) at the end of the common part of every
brief. Project-specific gates (which tests, which checks) belong in your project's own brief header; the ones below
are about the tracker, the register and the report, and hold for any project.

## Registers
- Every brief names the action it serves by its number in the action register. Report against that action as the
  owner worded it, not only against the brief: say plainly which part of the action your work does NOT do.
- You may not defer, narrow or drop any part of an action, and neither may a design debate. If a part cannot be done
  now, write "NOT DONE: <part>, because <reason>" at the top of your report. Only the owner defers or drops.
- A later ruling that makes earlier planned work unnecessary is reported to the lead as "this cancels <what>", never
  applied silently.
- The register is edited by the lead only. "Done" in the register means in a published build.

## Hand-over
1. Before hand-over: your branch is merged up to the current build-line tip, the project's proof is green on that
   merge, and you ran the checks of your own area. Commit and push the branch (never to main, never force).
2. Land queue: when your branch is pushed and ready, append ONE line to `land-queue.txt` in the project's work folder:
   `printf '%s | %s | %s | touches: %s\n' "$(date -u +%FT%TZ)" "$(git rev-parse --abbrev-ref HEAD)" "$(git rev-parse --short HEAD)" "<shared files changed, or none>" >> "$BL_OUT/land-queue.txt"`
   and after `touches:` the proof and the checks you ran (`proof: green <sha>`, `checks: <what>`). The lead merges
   oldest first and moves merged lines to `land-queue-done.txt` with "merged in build <n>". For a job on another
   machine the lead adds the line when the job is collected.
3. Your report has exactly these five parts:
   1. RESULT: done | partly done | not done, in one line. Branch and final commit hash.
   2. EVIDENCE: for every claim of "passes" / "fixed" / "faster", the exact command and the last lines of its output
      from THIS run.
   3. NOT DONE: each unfinished part and its reason (or "nothing").
   4. TOUCHES: generated files, shared fixtures, other shared files changed (or "none").
   5. REGISTER: the action numbers this moves, and the status you propose. The lead copies it; do not edit the register.
   (`collect.sh` shows the lead the line of the report that starts with RESULT, so keep that word.)
4. Tracker: live status is in the tracker. Always through the wrapper (`bin/bd.sh` on the lead's PC, the link's `bd` /
   `bd.cmd` on a worker), with `BEADS_ACTOR=<your branch or job name>`. Find your issue by its action number, take it
   (`update <id> --claim`, or `update <id> -a "$BEADS_ACTOR"` if it is already in progress), comment the branch and
   sha as you go, close it at hand-over only if the brief says the job finishes the action. Never run the bd program
   directly.

## Standing rules
- NO ACCEPTED FAILURES. There is no list of known, pre-existing or machine-only failures. A test that fails in your
  run is yours to look at: name its cause (file:line) and fix it at its source, or report it under NOT DONE with the
  cause and the one question that blocks the fix. Never write "fails on the base too" as a reason to leave it.
- PATHS. No script, test or report writes a machine path or address. Use the names from the machine's settings file
  (config/machines/<machine>.env, loaded by scripts/paths.sh or paths.ps1; in a brief, the header printed by
  scripts/brief-header.sh).
- TRACKER ON EVERY MACHINE. A worker reaches the tracker through the link (same command words; reads come from a copy a
  few minutes old, writes are applied at the next sync round). Every brief starts with the output of
  `scripts/brief-header.sh <machine>`, which carries the tracker lines. Launchers claim and comment by themselves when
  given the action.
- ONE PLACE FOR WHAT EVERY COMMAND NEEDS. Before adding code for something more than one command or module needs,
  find the one place that already does it and use it. If none exists, stop and tell the lead: making that one place is
  its own package. Say under TOUCHES any shared mechanism you used and any place you had to special-case.
- BRANCH CHECK before hand-over, in order: (1) the second-implementation question above; (2) re-read your own diff
  once for duplicated logic, helpers you could have called, dead code and needless branches, and fix them; then a
  code review and fix what it confirms; (3) the project's guard tests; (4) the usual proof. A refactor keeps behaviour
  identical and is its own commit.
- RE-PROVE ONLY THE DIFFERENCE. When a whole proof is red on a few files, fix them and prove those files plus what the
  fix reaches. No second whole run for the same line.
- A fixed regression gets a check that fails before the fix and passes after; name it in the report.
- Heavy runs (more than one test file) go to a worker machine, not the lead's PC; keep about 15% of that PC free.
- Never stop processes by name (`killall`, `pkill <name>`); stop only the process ids you started.

## Brief template (lead)
```
Package <ID>: <one behaviour>. Action <number>. Branch <b>, base <sha>. Read the common brief and docs/HANDOVER.md.
Observed: <exact message or steps, made-up data>.
Rule: <the ruling, one paragraph; who ruled>. Must not touch: <list>.
Expectations allowed to change: <named tests and why> | none.
Steps: 1. failing test first (stop if it does not reproduce). 2. fix. 3. docs.
Stop and ask (do not improvise) when: <design points>.
Hand over: the five-part report.
```
