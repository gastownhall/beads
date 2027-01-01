# Settings

Every script takes its folders, addresses and names from two kinds of file, never from a path written in the script:
- `config/project.env`: what is true for the project on every machine (copy `project.env.example`).
- `config/machines/<machine>.env`: one per computer, the same names on each (copy the `*.env.example` files). The three
  roles are fixed: `this-pc` (the lead's PC, where the tracker lives), `pc2` (a second Windows PC reached by ssh), and
  `server` (a Linux job server). Leave a worker out of `BL_MACHINES` if you do not have it.

Plain `NAME=value` lines, no quotes. `scripts/paths.sh` (bash), `scripts/paths.ps1` (PowerShell) and
`scripts/blconfig.py` (Python) load the machine file first, then `project.env`; which machine file: `BL_PATHS_MACHINE`
if set, else the file whose `HOSTNAMES=` line names this host, else `this-pc`. A value already set in the environment
wins, so one run can override one path. `BL_CONFIG` points at another settings folder (the fixture uses this).
A worker gets a copy of its own file as `paths.env` (`scripts/install.sh <machine>`). A brief never spells a path:
`scripts/brief-header.sh <machine>` prints the "Paths on this computer" block for the top of the brief.

| Name | Meaning |
|---|---|
| BL_PROJECT | project name shown in the page title |
| BL_HOME | the project's main folder (registers, takeover note) |
| BL_OUT | the project's work folder (land-queue.txt, build-runs/, cut.lock) |
| BL_DATA | flow data and the status page (lead's PC only) |
| BL_TRACKER | tracker folder: on the lead's PC the Beads database and program; on a worker the link folder |
| BL_REGISTER | the action register file (default BL_HOME/ACTION-REGISTER.md) |
| BL_ACTION_PREFIX | letter before an action number (default A) |
| BL_BRANCH_PREFIX | job branches are `<prefix>/<name>` |
| BL_GIT_REMOTE | remote that collected branches are pushed to; empty = never |
| BL_MACHINES | workers the sync visits |
| BL_BASH | bash program the Python scripts start the wrapper with |
| BL_JOBS, BL_REPOS, BL_SCRATCH | job briefs and logs, job clones or worktrees, throw-away files |
| BL_NODE, BL_GIT | node and git programs |
| BL_SSH_KEY, BL_SERVER, BL_SERVER_JOBS, BL_SERVER_REPO, BL_SERVER_CORES | the job server: key, user@host, jobs folder, bare repository, cores |
| BL_PC2_KEY, BL_PC2, BL_PC2_JOBS | the second PC: key, user@host, jobs folder |
| BL_PROCESS_NAMES, BL_JOB_PROCESS | process names counted as jobs |
| BL_SERVER_BUSY_PATTERN | `pgrep -f` pattern of proof and agent processes; wait-ended.sh asks the server with it before calling it idle |
| BL_CHECKS_MACHINE | machine that runs a build cut's checks phase (default pc2); usage.sh lists the cut there too |
| BL_AGENT_NAMES, BL_STAGE_WORKERS | page: agent display names (`key=Name,...`, matched against jobs.tsv's agent column) and who works stages 1-5 (`1=...|2=...`, `{builder}` = the job's agent) |
| BL_PLAN | the build plan file (default `$BL_DATA/build-plan.txt`) |
| BL_LEFTOVER_KINDS | kinds in seen.tsv reported as left over when older than a day |
| BL_CLAIM_GRACE_H | hours a hand claim counts as live (stagerule.py, for stage.py and settle.py) |
| BL_STAGE_CAP, BL_STAGE_SECS | most tracker calls (40) and seconds (120) the stage updater spends per round |
| BL_PUBLISH_BRANCH, BL_PUBLISH_FILES, BL_COMMIT_TRAILER | publish-workflow.sh |
| BL_TAKEOVER_FILE, BL_SCHEDULE_FILE, BL_DECISIONS_FILE, BL_QUESTIONS_FILE, BL_YEAR | status page inputs |
| BL_PLAYWRIGHT | folder holding node_modules/playwright, for pages/shot.cjs |
| BL_BD | the tracker wrapper every script calls (default bin/bd.sh); point it at another wrapper of the same tracker |
| BL_PC2_NAME, BL_PC2_LABEL | the second PC's name in the data files (jobs.tsv, running.tsv, usage.csv, refs/remotes/<name>, job kind; default pc2) and its label on the page; its settings file stays machines/pc2.env |
| BL_CHECKS_LABEL | text of the checks-phase row usage.sh writes for BL_CHECKS_MACHINE (default checks); a cut.lock also keeps that machine busy in wait-ended.sh |
| BL_CHECKED_WORDS, BL_VERDICT_WORDS | page wording for an action "in check" (defaults: checked it, check verdict) |
| BL_CITE_NOT_AFTER | page: a word after which (and one space) an id is not read as a decision citation |
| BL_DEFAULT_BUILDER | page: the builder named when no job or register owner gives one |
| BL_SEEN_APPS | seen.ps1: extra process kinds, `Kind=a.exe,b.exe;Other=c.exe` (sent along to the second PC) |
| BL_WT_REPORT_DIR | usage.sh: folder inside a second-PC job's worktree where its report is written (with <jobs folder>/<n>-REPORT.md, a report 15 min old without an end marker ends the job) |
| BL_JOB_MODEL_DEFAULT, BL_JOB_MODEL_<NAME> | job.sh: JOB_MODEL=<name> adds these arguments to a second-PC start (e.g. -Model ... -Advisor ...) |
| BL_BRIEF_APPEND, BL_BRIEF_HEADER | job.sh: a file appended to every brief; the header script (default scripts/brief-header.sh) |
| BL_BRIEF_RULES, BL_PRIVATE_NAMES | brief-from-row.py: the standing rules file (`{action_lower}` = action in lower case); a regex of names replaced by "the client" |
| BL_HEADER_HIDE, BL_HEADER_JOBS_NAME | brief-header.sh: regex of setting names left out of the block; the jobs-folder name the block points to (default BL_JOBS) |
| BL_QUEUE | job queue folder (default `$BL_DATA/job-queue`) for autostart.sh and watch-loop.sh |
| JOB_HOST, JOB_WT, JOB_RUNS, JOB_BASE_REF, JOB_REPO, OVERLAP_PATHS | autostart.sh conflict gate and overlap.sh: job server ssh host, worktrees and runs folders, base ref, bare repository, paths compared |
| BL_ANSWER_PORT, BL_ANSWER_LISTENER, BL_ANSWERS_DIR, BL_ANSWERS_NEW, BL_PAGE_PORT | answers from the page: listener port (8765), 0 = no listener, inbox (`$BL_DATA/inbox/answers`), the lead's list (`$BL_DATA/answers-new.txt`); page server port (8780) |
| BL_PUBLISH_STRIP, BL_PUBLISH_TRACKER_README | publish-workflow.sh: prefix dropped from published paths; where a copy of the tracker folder's README.md is published |
| BL_STAGE_TRIAL | stage.py: 1 = a trial against another tracker (own state file and lock) |
