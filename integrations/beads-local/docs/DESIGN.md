# Design: the tracker flow inside Beads, and one tabbed status page

Status: sections 2 and 3 (the status page) are built, as the Python page generators in `pages/`. Everything written as
`bd local ...` is DESIGN ONLY: no such command exists in this repository or in Beads 1.3.4. Today the same work is done
by the scripts in `scripts/` (table in section 1). This file is the specification the scripts are to be ported from.

Words used here: the **owner** asks for things and decides; the **lead** is the session (a person or an agent) that
plans, briefs, merges and keeps the register; a **job** is a helper session started on some machine with a brief; an
**action** is one request of the owner, a numbered row of the action register.

## 1. Scripts become Beads commands
One command group `bd local ...`; each replaces a script, same behaviour, with tests on made-up data:

| command (design) | script today | does |
|---|---|---|
| `bd local sync [machine...]` | sync.sh, apply.py | fetch queued requests from the other machines, apply, push the copy back |
| `bd local settle [--dry]` | settle.py | in_progress = a live job, for every issue that is not an open action's own (goes away where leases cover it, docs/CHANGES.md goal 3) |
| `bd local stage [--dry-run]` | stage.py, stagerule.py | write every open action's stage into its own issue: one `stage-*` label, status and assignee, a note per change (section 2a) |
| `bd local register report\|seed` | reconcile.py | compare with / seed from the action register |
| `bd local usage` | usage.sh | machine load and the list of running jobs (usage.csv, running.tsv) |
| `bd local collect` | collect.sh | bring finished jobs' reports and branches to the lead's PC |
| `bd local job start ...` | job.sh | start a job on a machine with its action number |
| `bd local loop [seconds]` | sync-loop.sh | the 3-minute round: settle, stage, sync, usage, collect, status page |
| `bd local dashboard [--out FILE] [--serve PORT]` | pages/*.py | the page below |

Machine addresses, keys and folders come ONLY from the machine settings files (no path written in code); the set of
machines and file locations is configuration, not code. Shelling out to ssh/scp/git is fine. A script stays until the
new command has run beside it for a day with the same output; then it becomes a one-line wrapper that calls the
command, so every existing caller keeps working.

## 2. The status page: one page, tabs
ONE self-contained HTML file (no network, no external scripts or fonts). In the design, `--serve PORT` serves the same
page on 127.0.0.1 only, rebuilt on each request.
Header (always visible): title; last published build; time the data was read and its age ("3 min ago", red when over
10 min); one line of counts. Under it the tab bar. The chosen tab is in the URL hash (#actions, #builds, #machines,
#jobs, #history, #health), so a reload or a shared link opens the same tab; Left/Right arrow keys move between tabs;
tabs are real buttons with aria roles; each tab shows its count as a small number.
1. **Actions** (default): the open actions with a five-stage status bar (the stage the tracker holds, section 2a,
   with what is happening now; grey "Stage unknown, tracker not updated" when the snapshot is over 10 minutes old or
   the issue carries no single stage label), curved lines to the build each is scheduled for; a click opens the full detail (what it entails, why it matters). A filter box (text, and chips: waiting on the
   owner / building / not scheduled).
2. **Builds**: one card per build, newest first: published or planned, what is in it (actions and branches from the
   land queue), time elapsed and expected finish (from build_times.py), the proof and check result.
3. **Machines**: one card per machine: CPU and memory NOW as two bars with the number; the share that must stay free on
   the lead's PC drawn as a mark; a line chart of CPU over the last 24 h (from usage.csv, inline SVG, no library); jobs
   running on it now with their action and how long; idle time today; a verdict line in plain words. Above the cards:
   one row "utilisation today" per machine.
4. **Jobs**: running now; finished today (job, machine, action, result, how long); claims with no live job (should be
   empty; if not, each with who and since when).
5. **History**: finished actions by build.
6. **Health**: the tracker itself: age of the last sync per machine, requests waiting or refused, the stage updater's
   last run (changes, waiting, failed, seconds; red when over 10 minutes old, failed or skipped), differences between
   the register and the tracker (including a register status word that contradicts the tracker's stage, report only),
   issues with no action number.
Look: one accent colour for the active tab; nothing wraps or clips at 1280 and at 1920 wide; tables scroll inside
their card, never the page sideways; empty states say what would appear there.
Private work never appears on the page: titles come from the register; free text written by jobs (result lines,
tracker comments, titles of issues a job filed) is not shown, only job names, branches and action numbers. The one
exception is the stage updater's own note ("stage: building, jobL7 on pc2 since 18:46"), which holds only those.
Proof: `pages/shot.cjs` takes a PNG of every tab at 1920x1080 and 1280x800 and fails on overflow, a wrapped header, a
network request or a page error.

## 2a. The stage rule (built: scripts/stagerule.py, scripts/stage.py)
The tracker holds each open action's live stage, written automatically every sync round; the page only reflects it and
never derives a stage itself. ONE rule module, `stagerule.py`, is shared by `stage.py` (writes), `settle.py` (stale
claims on other issues) and the page (the same register, schedule, land-queue and job parsers). Pure: local files only.

Stage of an open action, highest first (one label on the action's own issue, the oldest issue titled `A<n>:`):
| label | page stage | when |
|---|---|---|
| `stage-built` | 4 Built, waiting to merge | a line of land-queue.txt names the action (lines starting `#` are notes, not branches) |
| `stage-building` | 3 Building | a job runs on it now: a live job (listed in running.tsv) whose brief covers it (every action the brief names in its title or as `- A<n>:` items), or the issue is held by a live job, or held by hand (a session, not a job) and updated in the last BL_CLAIM_GRACE_H hours |
| `stage-worked-on` | 3, "job ended, not in the land queue" | a job that covered it ended and no land-queue line names it |
| `stage-designed` | 2 Designed or ruled | the register notes or a schedule row's ruling say ruled / design note / spec |
| `stage-asked` | 1 Asked | otherwise |
Done or dropped in the register is stage 5 from the register; no label is written.

"In progress" follows liveness only: the issue is `in_progress`, assigned to the holder, exactly while the action has a
holder (the current assignee if it is a live job covering it, so two jobs do not flap; else the newest covering job;
else any live job holding it; else a recent hand claim). An ended job's claim holds nothing. A job runs only while
running.tsv lists it: jobs.tsv's state can stay "running" after a crash. Blocked and closed issues keep their status.

Writes: only what differs, one `update` per issue (status in_progress/open, assignee, the new label in, the old out) and
one note per real transition ("stage: built, job/x @ 1234abc in the land queue"; none when an issue is first labelled
asked or designed). First labellings with nothing else changing go in one batched update per label. Never closes,
never touches priority or title, never touches issues without an action number. A round makes at most BL_STAGE_CAP
calls (40) in BL_STAGE_SECS seconds (120); the rest waits a round. Nothing is written when running.tsv is over 15 minutes
old. The last run is kept in stage-last.json for the Health tab. `scripts/test_stage.py` tests the rule on made-up data.

## 3. Always visible, and questions
- Above the tabs (not inside one): last published build, next expected publish, counts, and "Questions for you: N"
  as a button that jumps to a Questions block at the top of the Actions tab (red when N > 0).
- Questions come from a questions file (blocks `## Q<n>` with `- field: value` lines, kept by the lead) plus register
  rows waiting on the owner; deferred rows are never questions; answered ones go to History.
- Build times: each build node has a second line (published / being cut with elapsed and expected / planned with an
  estimate); per action an expected delivery. Estimates are made only from recorded times, never invented.
- The page reloads itself every 180 s; any page must refresh itself or say clearly how old it is.
- The two inner scroll areas (action list, build cards) keep their own scrolling; the tab bar and header stay fixed.

## 4. "Is it helping?"
A scorecard at the top of the Health tab: each line = value before the changes (a fixed, dated baseline), value now,
and a 7-day trend, recorded once per round by the loop, never hand-typed.

| measure | how it is counted |
|---|---|
| issues "in progress" with no live job | settle / lease check |
| remote requests waiting more than one round | sync |
| time of one tracker call (median of the round) | measured per call |
| jobs started with an action number and closed by themselves, no lead typing | launcher claims and closes / jobs ended |
| register and tracker disagree | register report |
| issues with no action number | list |
| idle machine-hours while work was ready | usage.csv x ready list |
| times the lead picked the next job from the tracker's ready list | jobs whose brief names an issue taken from `ready` |

The last three are the honest test of "working list": if they do not move, the tracker is still only a log.
(When the first project measured its baseline: 106 of 116 "in progress" issues had no live job, 49 remote requests had
waited more than one round, one call took 3 to 14 s, 24 issues had no action number.)

## 5. The tracker does the hand work
Automatic starts, inside rails. Built AFTER speed and the action key (docs/CHANGES.md goals 1 and 2).
### 5a. Pipeline states on an issue (replaces the land-queue file and the lead's copying)
ready -> building (live job, lease) -> built (branch + sha recorded by the job at its end) -> checked (branch check
recorded) -> proven (proof verdict for that sha read by the loop; red = back to built with the failing files as a
comment) -> merged (lead only) -> published (lead only, with the build number).
A state can only be entered with its evidence (sha, verdict line, build number). `bd local queue` prints what waits
for the lead at each state, oldest first; the Builds tab shows the same. Dependencies between issues use Beads' own
links, so `ready` is true.
### 5b. Dispatcher: `bd local dispatch [--dry]`, run by the loop
Starts a job only when ALL hold: the issue is ready (no open dependency); it carries a brief file AND the label
`brief-approved`, which only the actor `lead` may set; the brief names its machine kind and its data class; a machine
of that kind has room (caps in config); and the per-day start cap is not reached.
Never: work of a data class on a worker kind that may not see it; merges, cuts, publishes, pushes to main; a second job
on an issue that has a live one; anything while the stop-switch file exists (the owner or the lead creates it).
Keeping the lead in the loop: every start and every job end is one line in a dispatch log and on the Jobs tab, and the
loop writes a "for the lead" note each round: what it started, what finished and needs reading, what is red, which
machines are idle with nothing approved to run (= the lead owes briefs). A job that fails twice on the same issue is
not started a third time. First week: `--dry` only prints what it would start; it goes live when a day of dry runs
matches what the lead started by hand.
### 5c. One record
`bd local register write` produces the action register from the tracker (the owner's wording of each request and the
dated notes are fields of the issue). Until it has matched the hand-kept file for three days it writes beside it and
`register report` lists the differences. "Deferred" and "dropped" can be set only with the owner's words quoted.

## 6. Standing
This spec is never finished. Each hand step the lead still does that the tracker could do is added with its date and
built into `bd local ...`. First entries: reading each job's report from the other machine by hand (collect attaches
it to the issue); announcing a new build-line tip to every session by message (a tracker fact that briefs read);
moving merged land-queue lines and writing the takeover note (produced from the pipeline states); re-arming the load
monitor by hand (part of the loop).

## 7. A red proof is re-proved by its difference only
- GREEN: the issue (or the build line) becomes `proven` with the sha and the verdict line.
- RED: the failing test files are stored on the issue with the red sha; the state goes back to `built`. Nothing is
  re-run by itself.
- When a new sha arrives after a red proof, the tracker starts ONLY the difference: the stored failing files plus what
  the fix reaches. It never starts a second whole run for the same line. Green on that run + the earlier whole run =
  `proven`, recorded as both shas.
- A whole run is started at most once per build line, and once at night; a second is refused with the reason unless
  the lead passes `--whole "<why>"` (logged, shown on the Builds tab). Window or UI checks follow the same rule.

## 8. The tracker carries the work across an account or session switch
Nothing needed to continue may live only in a conversation or an account. It lives in the tracker folder.
- **History.** Every job start and end, every state change with its evidence, every ruling of the lead and every
  decision of the owner is a record on its issue, with date and actor (`bd local rule`, `bd local decide`).
- **Next jobs.** The queue is the tracker: issues with an approved brief, in priority order, each with its brief file,
  machine kind and data class. A new session does not have to be told what is next.
- **`bd local takeover`** prints, in under two screens, what a new lead session needs first: the published build and
  the build line tip; what is running where; what is finished and unread; what is red; proofs in flight; rulings a
  session is waiting for; questions open with the owner; the next approved jobs; the files to read after that.
- **`bd local handover "<note>"`**: what the leaving session adds in its own words. Called at the end of every turn
  that changed something, so a session that runs out mid-turn has left its last state behind.
- **Jobs that die with the account.** The lease expires, the issue returns to ready with its brief still approved and
  the note "worker lost", and the dispatcher starts it again from the branch the dead job pushed, if there is one. A job
  record keeps which tool and model ran it, never credentials or an account's address ("account 1", "account 2").
Test: a fresh session given nothing but the takeover output states correctly what is published, what runs, what waits
for it and what to start next.

## 9. Working rules live in the tracker
- **A rule is a record**, not a paragraph in a file: one sentence of what to do; why (the incident or the owner's
  words, dated); who set it; who it binds (lead | session | helper | all); state (in force | superseded | dropped);
  and, where it can be counted, the scorecard measure it is meant to move. `bd local rule add|supersede|drop|list|show`.
- **Given to every session without asking.** Takeover starts with the rules that bind the lead; `bd local brief
  <issue>` puts the rules that bind a helper at the top of the brief. A helper never sees a rule scoped to the lead.
- **Improved, not rewritten.** `bd local lesson "<what cost time, what to do instead>"` files a candidate; the next lead
  session turns each into a rule, merges it, or discards it with a reason. A rule whose measure has not moved in two
  weeks is listed for review, so the set gets shorter and sharper instead of longer.
- Lead-scoped rules may name private things, so they are NOT in the copy pushed to worker machines; helper-scoped
  rules must contain no private name (checked at `rule add`).
- A seventh tab, **Rules**: in force by who they bind, changed this week, candidates waiting.

## 10. Long term, and for other projects
- **Nothing project-specific in the code.** No project name, no action-number format, no file name, no machine name,
  no proof command in source. All of it is a **project profile** (`.beads/local.yaml` in each tracker folder): the
  action-key pattern, where the register is and its column layout, the machines and how to reach them, the commands
  for "prove", "re-prove the difference", "branch check", "cut", "window checks", the pipeline's states and which need
  the lead, the status page's tabs and titles, data classes and which worker kinds may see which. A made-up profile
  ("sample") is the test fixture, so every feature is tested on a project that is not a real one.
- **One program, many projects.** One install serves several tracker folders; `bd local projects` lists them; the
  dispatcher's caps are per machine across ALL projects.
- **Rules at two levels**: `general` (how the team works on any project) and `project`.
- **A new project in minutes**: `bd local init <folder>` creates the tracker folder, a profile from the sample, the
  general rules, an empty register and the status page.
- **Changes stay in as few places as possible** (a `local` package plus small, listed hooks in upstream files) so a
  newer upstream Beads can be merged; docs/CHANGES.md lists every upstream file to be touched and why.
- **Upgrades never lose data.** Every change of stored shape comes with a migration and its dry run; the program
  refuses a tracker folder newer than itself; before a migration it writes a dated backup beside the database.
