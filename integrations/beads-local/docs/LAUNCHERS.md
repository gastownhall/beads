# Launchers: what the flow expects on the worker machines

The flow starts and watches jobs through small launcher scripts on each worker. Two are in `remote/`
(`start-job.ps1` for the Windows PC, and the tracker link); the server-side launchers are NOT shipped, because they
wrap whatever command-line agent your team uses. This is the contract they must keep.

## Layout on a worker
Windows PC ("pc2"), jobs folder = its BL_JOBS:
  paths.env (from `scripts/install.sh pc2`), start-job.ps1 (copy of remote/start-job.ps1),
  tracker/ = bd.cmd + bd-link.mjs (copies of remote/), where snapshot/, outbox/ and results.log appear.
Linux server, jobs folder = BL_SERVER_JOBS under the account's home:
  runs/paths.env and runs/paths.sh (from `scripts/install.sh server`), bin/run-<kind>.sh (yours),
  tracker/ = bd + bd-link.mjs (copies of remote/), a bare git repository (BL_SERVER_REPO) the jobs push to.
`scripts/install.sh pc2|server` makes these folders and copies the settings and the tracker link (and, on the Windows
PC, `start-job.ps1` when there is none yet). The launchers in bin/ and the bare repository are a hand step.

## Windows PC: remote/start-job.ps1
`job.sh start pc2 NAME ACTION DIR BRIEF` pushes the brief into the jobs folder and runs
`start-job.ps1 -Name NAME -Dir DIR -Brief <brief> -Issue ACTION` there. It writes `NAME.start`, claims the issue
through the link, pipes the brief to the agent program (as shipped: the Claude Code CLI; change the one line that starts
it for another tool, and the -Model/-Advisor defaults for your models), writes `NAME.log`, then `NAME.end` ("exit <code>
<time>") and a closing comment. A job named `jobL<n>` is expected to leave `L<n>-REPORT.md` and may leave
`L<n>*.bundle` (git bundles) in the jobs folder; `collect.sh` brings both home and fetches the bundle heads as
`refs/remotes/pc2/*`. `usage.sh` lists `job*.start` files without a matching `.end` as running.

## Linux server: bin/run-<kind>.sh NAME BASE ACTION  (you write these)
`job.sh start <kind> NAME ACTION BASE BRIEF` copies the brief to `runs/task-<kind>-NAME.prompt` and runs
`bin/run-<kind>.sh NAME BASE ACTION`. The kinds wired into job.sh, collect.sh, usage.sh and the page are `astra` and
`grok` (the names of the two agent tools the first project ran there); to use other names, change them in those four
places. A launcher must:
1. start the agent detached, in a worktree or clone at BASE, on a branch `<BL_BRANCH_PREFIX>/<kind>-NAME`, and return
   at once: `setsid nohup <command> > <log> 2>&1 < /dev/null &` as a command of its own (not after `cd ... &&`, which
   keeps the ssh session open until the job ends, so `job.sh start` waits for the whole job);
2. set `BEADS_ACTOR=<kind>-NAME`; if ACTION is given: `tracker/bd update ACTION --claim` at the start and
   `tracker/bd comments add ACTION "job <kind>-NAME ended ..."` at the end;
3. keep the agent's reply in `runs/<kind>-NAME.md` (a line starting with RESULT is shown to the lead);
4. push the branch to the bare repository; then write `runs/<kind>-NAME.end` (one line: exit code and time).
`usage.sh` finds running server jobs in the process list by the text `runs/astra-NAME.md` or `task-grok-NAME.prompt`
in a command line, and proof runs by `prove-ref <ref> <tier>`; keep those words in your launcher's command line or
adjust the two patterns in usage.sh.

## Optional files on the lead's PC
`usage.sh`, `load-watch.sh` and the page also look at `heavy.lock/owner`, `cut.lock` (+ `cut-lock-lib.sh`),
`build-runs/` and `land-queue.txt` in BL_OUT: products of a project's own build-cut scripts, which are not part of this
repository. Without them those lines are simply empty.
