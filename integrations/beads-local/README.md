# Beads Local

A thin layer around [Beads](https://github.com/steveyegge/beads) (v1.3.4, commit 7ef2fd05e, MIT) for running one
project with several helper sessions on several machines. **Beads is its authors' work, not ours**; this repository
holds only the wrappers, scripts and pages we put around the unmodified program (see THIRD-PARTY.md). It contains no
Beads source, no Beads program and no project data.

## The problem it solves
- **Work tracking that lives in files, not in a chat.** When a session ends, an account runs out or a different person
  takes over, the list of what was asked, who is doing what and what is finished must still be there. Here it is a
  Beads database in a folder on one PC plus a plain Markdown register; any new session reads it and continues.
- **Jobs on several machines.** One command starts a helper job on a second PC or a job server with its action number;
  the job claims and comments on its issue from there; finished work is brought home without anyone asking.
- **One status page.** A single self-contained HTML file with tabs: actions and the build each is aimed at, builds,
  machine load, jobs, history, and the health of the tracker itself.

![Actions tab](docs/screenshots/actions.png)

More pictures (all from the made-up project in `examples/fixture`): [builds](docs/screenshots/builds.png),
[machines](docs/screenshots/machines.png), [jobs](docs/screenshots/jobs.png), [history](docs/screenshots/history.png),
[health](docs/screenshots/health.png), [an action's detail](docs/screenshots/actions-detail.png).

## How it fits together
```
 owner's requests                      lead's PC ("this-pc")                          workers
 ----------------                      ---------------------                          -------
 ACTION-REGISTER.md  --reconcile.py-->  tracker folder (.beads, bd)                   pc2 (Windows, ssh)
 (one row per action)   seed / report        ^   through bin/bd.sh only               server (Linux, ssh)
                                             |
        sync-loop.sh, every 3 minutes:       |
          sync.sh     settle.py  ............+  "in progress" = a live job (issues other than an action's own)
                      stage.py   ............+  each open action's stage -> its issue (label, status, note)
                      fetch outbox/*.json  <----------------------------------  bd-link.mjs queues writes
                      apply.py (fixed command shapes, as the job that asked)    (claim, comment, close, create)
                      push snapshot/ + results.log  ------------------------->  bd-link.mjs answers reads
          collect.sh  finished jobs: reports, bundles, branches  <------------  NAME.end, reports, branches
          usage.sh    usage.csv, running.tsv, seen.tsv  <----------------------  CPU, memory, live jobs, own process lists
          pages/      dashboard.py + actions-map.py  ->  actions-map.html
          selfcheck.py  (after the page, so the page-age check sees this round)
          publish-workflow.sh (every 10th round, optional)

 job.sh start <kind> NAME <action> BASE BRIEF  ---- brief + launcher ---------> start-job.ps1 / run-<kind>.sh
 load-watch.sh [seconds]   waits, then prints the load report, the digest and a VERDICT line for the lead
```
The register stays the owner's record ("Done" = in a published build; the lead edits it). The tracker holds live
status. `reconcile.py report` lists every difference between the two.

**The page reflects the tracker.** Every round `stage.py` works out each open action's stage with one rule
(`stagerule.py`, docs/DESIGN.md section 2a: built = in the land queue, building = a live job on it, worked-on = its job
ended with nothing in the land queue, designed = ruled or specified, else asked) and writes it into the action's own
issue: one `stage-*` label, `in_progress` and the holder exactly while a live job (or a recent hand claim) holds it, and
a note on each change. The page never works a stage out itself: it shows the label from the snapshot, and a grey
"tracker not updated" bar when the snapshot is over 10 minutes old. Try it without writing anything:
`python scripts/stage.py --dry-run` (add `--issues <BL_DATA>/snapshot/issues.json` to read a saved list instead of the
tracker; without `--dry-run` that still writes to the tracker).

## Quick start (Windows + Git Bash; a Linux job server is optional)
Needs: Git for Windows (Git Bash), Python 3, Node (only on workers and for screenshots), OpenSSH keys to the workers.

1. Look first, with made-up data and nothing installed:
   `bash examples/render-fixture.sh /c/tmp/bl-demo` then open `actions-map.html` in the `data` folder it names.
2. Settings: copy `config/project.env.example` to `config/project.env` and `config/machines/this-pc.env.example` to
   `config/machines/this-pc.env`; fill them in (config/README.md). `BL_TRACKER` and `BL_DATA` are folders OUTSIDE this
   repository, and the tracker folder is not inside any git repository. `BL_HOME` is the project's git checkout
   (collected job branches are fetched into it).
3. Beads: `bash bin/fetch-beads.sh` says where to get v1.3.4 and where to put `bd.exe` (`<BL_TRACKER>/bin/`). Create
   the database once, through the wrapper: `bash bin/bd.sh init -p <short prefix>` (issues are then named
   `<prefix>-xxx`). The wrapper runs it inside the tracker folder whatever folder you are in, with no agent files, no
   git hooks and no questions: a local database, no remote. Never run the bd program's own `init` from a project
   folder: it writes agent files into that folder and takes its git remote as the database's sync remote. From then
   on never run the bd program directly. `init` is refused when the tracker folder sits inside a git repository with a
   remote (the program would adopt that remote too; `BD_NO_REMOTE_ADOPT` does not stop it in 1.3.4).
4. Register: write `ACTION-REGISTER.md` in your project folder: a Markdown table with one row per request,
   `| A1 | asked | request | status | who | when | notes |` (see `examples/fixture/project/`). Then
   `python scripts/reconcile.py seed` makes one issue per row and `python scripts/reconcile.py report` shows differences.
5. The loop: `bash scripts/sync-loop.sh &` (one copy; it writes the page every 3 minutes). Without workers it
   reports them as not reachable each round and carries on.
6. Workers (optional): copy the `pc2` / `server` machine files and fill them in, then `bash scripts/install.sh pc2`
   and `bash scripts/install.sh server`: each makes the worker's folders and puts its settings and the tracker link
   there (on pc2 also `start-job.ps1`, unless one is already there: edit its one agent line for your tool). Write your
   server launchers (docs/LAUNCHERS.md) and make the bare repository there (`git init --bare`, with your base branch
   pushed to it). Run `bash scripts/sync.sh` once: until the first round a worker's `bd` answers "no snapshot yet"
   (exit 3). Start jobs only through `bash scripts/job.sh start ...` (try `--dry-run` first; on pc2 the job name must
   be `jobL<n>` for its report `L<n>-REPORT.md` to be collected). A start needs `JOB_SIZE=S|M|L` (S under 1 h, M 1-3 h, L 3 h or more, planned up front) and `JOB_SIZE_WHY`; the size is stored as a `size-*` label in the tracker and shown as a badge on the page (docs/DASHBOARD.md).
7. Check the page: `. scripts/paths.sh; "$BL_NODE" pages/shot.cjs "$BL_DATA" <a folder for the pictures>` must end with
   ALL CHECKS PASSED (needs `BL_PLAYWRIGHT`; an open action A3 and a row with the word "undo", or pass your own two).

## The five tracker commands
`B=bin/bd.sh` on the lead's PC (Git Bash; `bin\bd.cmd` from cmd or PowerShell); on a worker the link's `bd` / `bd.cmd`
with the same words. First say who you are: `export BEADS_ACTOR=<your branch or job name>` (default: lead).
1. Ready work:  `$B ready --json`  (open, unblocked; `$B list --status in_progress` for work in hand)
2. Take it:     `$B update <id> --claim`  (already in progress: `$B update <id> -a "$BEADS_ACTOR"`)
3. Progress:    `$B comments add <id> "branch <b> commit <sha>: <what changed>"`
4. Hand over:   `$B close <id> --reason "branch <b> sha <sha>; <proof command> green"`
5. Look:        `$B show <id>`  (find by action number: `$B list --label A12`; on a worker `A12` works in place of an id)

Rule: claim before you start, close with the branch and sha. "In progress" means a job is working on it now:
`stage.py` (an open action's own issue) and `settle.py` (every other issue) put an in-progress issue back to open when
no live job holds it; a hand claim (a name that is no job) counts for 6 hours after its last update (BL_CLAIM_GRACE_H).
`settle.py` adds the label `worked-on`; `stage.py` sets the stage label (`stage-worked-on` when its job ended).
A session on the lead's PC is not in the list of running jobs, so it claims or comments at least that often.

## Job queue: work starts by itself

Write briefs ahead into `job-queue/NN-name.md` (`scripts/brief-from-row.py A<n> "instructions"` builds one from the register row).
The first line says who builds it: `<!-- queue: builder=grok name=x action=A1 size=S why=".." base=main -->`.
`scripts/autostart.sh`, run by the sync loop every 3 minutes, starts the oldest briefs while a builder has free slots
(`MAX_GROK`, `MAX_ASTRA`, `MAX_WIN`), so machines never wait for the lead. When fewer than `QUEUE_LOW` (4) briefs are left,
the watch loop says "job queue low". Refill the queue at every publish, on that alert, and once each morning.

## What is where
| folder | holds |
|---|---|
| `bin/` | `bd.sh`, `bd.cmd` (the wrappers: metrics off, no remote adoption, profile redirected into the tracker folder), `fetch-beads.sh`, `build-local.ps1` |
| `scripts/` | the flow: `sync-loop.sh`, `sync.sh`, `apply.py`, `settle.py`, `stage.py` with its rule `stagerule.py` and test `test_stage.py`, `reconcile.py`, `collect.sh`, `usage.sh`, `digest.py`, `job.sh`, `load-watch.sh`, `load-report.sh`, `publish-workflow.sh`, `fill-targets.py`, `ask.py` (a question for the owner onto the page), `seen.ps1` and `seen-server.sh` (a machine's own process list, for usage.sh), `wait-ended.sh`, `brief-header.sh`, `install.sh`, and the settings loaders `paths.sh`, `paths.ps1`, `blconfig.py` |
| `pages/` | the status page: `actions-map.py`, `tabs.py`, `dashboard.py`, `build_times.py`; `shot.cjs` (screenshots and layout checks) |
| `remote/` | what runs on or talks to a worker: the tracker link (`bd`, `bd.cmd`, `bd-link.mjs`), `run.sh` / `push.sh` (PowerShell and files to the second PC over ssh), `start-job.ps1` |
| `config/` | settings templates (config/README.md) |
| `docs/` | `DESIGN.md` (the specification, incl. what is not built), `CHANGES.md` (measurements and the planned fork), `HANDOVER.md` (rules for sessions and jobs), `DASHBOARD.md` (page inputs), `LAUNCHERS.md` (worker contract) |
| `examples/` | a made-up project and `render-fixture.sh` |

Open the page on a phone: `http://<this PC's address>:8780/` on the same network; private addresses only; read only plus answering questions (docs/DASHBOARD.md).

## Known limits (honestly)
- **Slow calls.** One tracker call takes 2-4 s on Windows (about 1 s is program start; measurements in
  docs/CHANGES.md). Run `bd gc --skip-decay` now and then: it halved every call for us.
- **Embedded mode serialises.** Concurrent calls queue on one lock; they succeed, one after another.
- **The stage updater can lag a round.** Each label or note it writes is one tracker call of 2-4 s, so a round makes at
  most BL_STAGE_CAP calls (40) within BL_STAGE_SECS (120 s); when many actions change at once (the first run on a full
  register, or a job covering many actions) the rest is written in the next round, and until then the page shows the
  stage the tracker still holds. The Health tab shows how many changes are waiting. It writes nothing while
  running.tsv is over 15 minutes old, and the page goes grey ("tracker not updated") when the snapshot is over
  10 minutes old.
- **The sync loop must be kept alive** by a session or a scheduled task; nothing restarts it after a reboot.
  `load-watch.sh` says when it is not running. A worker's reads are as old as the last round; its writes wait for it.
- **`bd local ...` / `bd <project> ...` subcommands are design only** (docs/DESIGN.md). Everything runs as the scripts
  here, around unmodified Beads.
- **Three fixed machine roles** (`this-pc`, `pc2` = Windows worker, `server` = Linux worker) and two server job kinds
  (`astra`, `grok`) are wired into sync.sh, collect.sh, usage.sh, job.sh and the page. More or other machines mean
  editing those scripts.
- **The status page reads action numbers as `A<n>`** (and `D<n>` for early finished rows), three-digit build numbers
  and dates like `7 Dec 08:30` without a year (BL_YEAR, default the current year). `BL_ACTION_PREFIX` changes the
  prefix for the flow scripts only.
- **The Builds tab and the estimates assume a "build cut" pipeline** that leaves `build-runs/` step files and a
  `cut.lock`; those scripts are a project's own and are not here. Without them the tab is mostly empty.
- **Server launchers are not shipped** (docs/LAUNCHERS.md); `start-job.ps1` starts the Claude Code CLI as written.
- `job.sh stop` only prints the command. `publish-workflow.sh` and `collect.sh` push to a git remote when
  `BL_GIT_REMOTE` is set; leave it empty until you have read them.
- **Jobs seen on the server are everyone's.** `usage.sh` and `load-report.sh` read the server's whole process list, so
  jobs of another project on the same account show in `running.tsv` and on the page.
- **A job that ends before a usage round sees it** stays `started` in `jobs.tsv`; `job.sh list` shows it as ended once
  it is collected. A job whose launcher returned 0 and then died at once stays `started` for good. Server rows in
  `running.tsv` carry no action number: `stage.py` still finds the action through the job's row in `jobs.tsv` (its
  action and every action its brief names); a server job not started by `job.sh` holds only an issue it claimed.
- **A job just started counts as ended for one round.** Only `running.tsv` says what runs, and `usage.sh` writes it
  after `sync.sh` in each round; until then `stage.py` sees the new job in `jobs.tsv` only, so its action shows
  `stage-worked-on` (and its launcher's claim goes back to open with a note) for one round, then `stage-building`.
  `wait-ended.sh` does not call a machine idle in that gap: a job started in the last 6 minutes (jobs.tsv) counts as
  busy, and before calling the server idle it asks the server (`pgrep -f` with `BL_SERVER_BUSY_PATTERN`).
- **What one live trial covered** (Windows 11 + Git Bash lead, a second Windows PC, a Linux server, made-up project,
  Beads 1.3.4 program copied from a working tracker): `bd.sh init` and `bd.cmd init`, `reconcile.py seed` / `report`,
  the five commands, `install.sh` for both workers, worker reads and queued claims and comments (quotes, `$`, `%`
  survive), `sync.sh`, `apply.py`, `settle.py`, `collect.sh` (report, a bundle put there by hand, server branch), `usage.sh`, `digest.py`,
  both page generators, `shot.cjs` (ALL CHECKS PASSED), two rounds of `sync-loop.sh`, `job.sh` dry-run and real starts
  on both workers with stand-in launchers, and `load-watch.sh`.
  **Not run:** `install.sh pc2` copying a fresh `start-job.ps1` (one was already there), `fetch-beads.sh --source` and `build-local.ps1`, a downloaded release of the program, the shipped agent
  line of `start-job.ps1`, the `grok` job kind, `publish-workflow.sh` and any push to `BL_GIT_REMOTE`, `settle.py`
  putting a stale claim back to open (needs 6 hours), `reconcile.py from-register`, `fill-targets.py` on real data,
  an unreachable worker, and `bin/bd.sh` on Linux or macOS.
  **Stage updater, later the same day:** `stage.py` run once for real against that trial tracker with an empty list of running jobs
  (10 issues labelled in 12 calls, 22 s; a dry run right after found nothing to change), and `--dry-run` against the
  fixture. Not run: a round inside `sync-loop.sh` with live jobs, and a round that hits its call cap.

## Licence
Our layer: MIT (LICENSE). Beads: MIT, copyright its contributors (LICENSE-BEADS, THIRD-PARTY.md).
