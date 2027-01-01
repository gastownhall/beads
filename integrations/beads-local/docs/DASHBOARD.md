# The status page

One tabbed page, `actions-map.html` in the data folder (BL_DATA). It refreshes itself every 3 minutes and shows how old
its data is (red over 10 min). `dashboard.html` is a redirect to `actions-map.html#machines`. Tabs (in the URL hash,
Left/Right keys move): Actions, Builds, Machines, Jobs, History, Health.

Written each round by `scripts/sync-loop.sh`: `python pages/dashboard.py` (the redirect) then
`python pages/actions-map.py` (the page; `python pages/tabs.py` does the same), then `scripts/selfcheck.py`. About 0.6 s together. Local files only:
no ssh, no tracker calls.

Files: `actions-map.py` parses the registers and renders the Actions and History blocks; `tabs.py` is the page, the tab
bar and the Builds, Machines, Jobs and Health tabs; `dashboard.py` reads usage.csv, running.tsv, jobs.tsv, the
snapshot and the loop log for them; `build_times.py` reads recorded build times and makes estimates only from them.
The register, schedule, land-queue and job parsers are `scripts/stagerule.py`, shared with the stage updater.
Free text written by jobs (result lines, tracker comments, titles of issues a job filed) is not shown.

The page reflects the tracker: an open action's stage is the one `stage-*` label of its own issue in
`snapshot/issues.json`, written there by `scripts/stage.py` (docs/DESIGN.md section 2a); "now: ..." under the bar is the
updater's last "stage: ..." note and the issue's holder. When the snapshot is over 10 minutes old, or the issue has no
single stage label, the bar is grey: "Stage unknown, tracker not updated".

Who works each stage: every segment's hover names its worker. The builder is the agent column of the action's latest
line in jobs.tsv (display names from `BL_AGENT_NAMES`, e.g. `grok=Grok,astra=Astra`), else a name from the register's
"who" cell; the other stages' roles come from `BL_STAGE_WORKERS` (`2=the lead designs|3={builder} codes; ...`). While
that job is started or running, the next stage blinks and the agent's name stands in front of the bar.

Build cards: when the build plan (`BL_PLAN`, default `$BL_DATA/build-plan.txt`, see docs/BUILD-PLAN.md) exists, only its
five builds (plus a build being cut) get cards; actions in its future pool (register "when" = `future (plan)`) form the
"Future builds" group. An action's time estimate shows only once it is built (stage 4 or later).

Questions: open blocks of OWNER-QUESTIONS.md are cards with their options; `- default: N` marks the lead's default.
Add one with `python scripts/ask.py A7 "question" "option 1 | option 2" [default] [blocks] [why]`, which appends the
next `## Q<n>` block and redraws the page.

Machine cards: "Seen on the machine" lists what the machine's own process list shows (seen.tsv, written by usage.sh
from scripts/seen.ps1 and scripts/seen-server.sh: kind, processes, oldest, cores in use), so work no agent registered
still shows; kinds in `BL_LEFTOVER_KINDS` older than a day are named as left over. A machine with low CPU but jobs
running reads "Light load ... with N job(s) running", not "Idle".

What it reads (all optional except the register; a missing file gives an empty block):
| file | where | holds |
|---|---|---|
| action register (BL_REGISTER) | BL_HOME | one table row per action: `\| A7 \| asked \| request \| status \| who \| when \| notes \|` (7 cells); a 5-cell row `\| D1 \| asked \| request \| done in \| proof \|` is an early finished item; a 4-cell row is a dropped action |
| TAKEOVER.md | BL_HOME | lines `PUBLISHED build 103 = <sha> (5 Dec 14:10)` or `5 Dec 14:10: PUBLISHED build 103`, and `BUILD 104 LINE = <branch> @ <sha> (7 Dec 08:30; medium green)` |
| SCHEDULE.md | BL_HOME | rows `\| slot \| U1 \| concern \| package \| size \| builder \| depends \| guard \| ruling \| state \|`; action numbers in concern/package tie a row to actions |
| DECISIONS-REGISTER.md | BL_HOME | rows `\| P1 \| date \| decision \| status \| evidence \|` |
| OWNER-QUESTIONS.md | BL_HOME | blocks `## Q1 title` with `- asked:`, `- status: open\|answered`, `- action:`, `- question:`, `- options: a \| b`, `- default: N`, `- answer:` |
| land-queue.txt, land-queue-done.txt | BL_OUT | one line per branch waiting / merged ("merged in build 104") |
| build-runs/<n>/<step>.rc | BL_OUT | `<step> rc=0 240s`, file time = step end; steps a_affected b_build c_medium d_checks e_print f_timing |
| cut.lock | BL_OUT | `build=`, `start=`, `phase=` lines while a build is being cut |
| jobs.tsv, running.tsv, usage.csv, seen.tsv, build-plan.txt, snapshot/, sync-loop.log, action-why.json | BL_DATA | written by the flow scripts |
| stage-last.json | BL_DATA | the stage updater's last run (`at`, `changes`, `waiting`, `failed`, `seconds`, `skipped`) for the Health tab |

Statuses the page understands at the start of the status cell: Done, Dropped, Waiting on owner, Deferred, Blocked,
Standing, Not started, In progress, In check. Build numbers are three digits. Dates are written `7 Dec 08:30`.

Proof: `node pages/shot.cjs <folder of the page> <folder for the PNGs> [ACTION] [WORD]` (Playwright) screenshots every
tab at 1920x1080 and 1280x800 and fails on sideways overflow, a wrapped header or tab bar, a network request or a page
error. The pictures in docs/screenshots were made this way from the made-up project in examples/fixture
(`bash examples/render-fixture.sh <folder>`).

Starting jobs (always through the front door, so it is recorded in jobs.tsv):
  bash scripts/job.sh start <pc2|astra|grok> <NAME> <action> <base-or-repo-dir> <brief-file>
  bash scripts/job.sh --dry-run start ...   (prints the steps, writes nothing)
  bash scripts/job.sh list | stop NAME      (state started/running/ended, set by usage.sh; stop only prints the command)
It refuses a missing brief, a reused name, or an action that is not in the register, or a start without a size.

Job sizes. The planner decides every job's size when planning it: S (under 1 hour), M (1-3 hours), L (3 hours or more),
and starts the job with JOB_SIZE=S|M|L JOB_SIZE_WHY="one line". job.sh appends name, size and why to job-size.tsv (in BL_DATA)
and runs scripts/size.py, which stores the size as a `size-S|M|L` label on the action's own issue in the tracker database
(plus a comment with the reason). The page shows a coloured S/M/L badge (green, amber, red) before the stage bar of every
open action that has a size; the hover reads "small/medium/large job: why". The label wins over job-size.tsv.

The status line under each stage bar is composed when the page is drawn, from the live jobs and the tracker's note: "being
worked on by <agent> (<size> job <name> on <machine>, since <time>)" while a job runs (found through the tracker's holder too,
so an action covered by a job filed under another action shows it); "finished on branch <b @ sha>; it goes into the next build
that is cut" once built; "the last job (<job> on <machine>) ended without a branch ready to merge, so the work is unfinished and
needs a new job" when it stopped; for an action whose register status starts "In check": "built; <job> on <machine> checked it
in the window (<status>); it waits for its verdict in a build". Stale notes ("still running", "now:") are dropped. The Who
cell shows the worker's name in full; the register's owner text is the hover.

NOT in it yet:
- Real stopping: job.sh stop only prints the command.
- Jobs started outside job.sh appear only through in_progress issues that have an assignee, not as jobs.
- The log keeps only 400 lines, so "finished today" and "needs the lead" see only recent rounds.
- Memory/CPU history beyond usage.csv; no per-job CPU.

## Open the page on a phone

Open `http://<this PC's address>:8780/` on the same network (port: `BL_PAGE_PORT`). `scripts/page-server.py` serves the page to private addresses only (loopback, 10.x, 172.16-31.x), read only; the only thing it forwards is `POST /answer` to a local answer listener (`BL_ANSWER_PORT`, default 8765) when one runs. `scripts/sync.sh` starts it when nothing answers on its port.
