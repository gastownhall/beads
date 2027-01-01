# Planned changes to Beads (measurements and design)

Base: Beads v1.3.4, upstream commit 7ef2fd05e, UNMODIFIED. This repository ships no Beads source and no changed Beads.
What follows is (1) what was measured on the unmodified program, (2) the design of the changes we intend to make in a
fork, and (3) what trial builds of that design taught us. Nothing in sections "Goal 1-4" marked as proposed exists in
the program you get from `bin/fetch-beads.sh`.

## Goal 1: speed

### Measurements
On a copy of a live tracker folder (about 200 issues, embedded mode, Windows 11, 8 cores, PC busy, numbers noisy),
10 calls each, through the wrapper:

| state | show median | list median | update median | comments add median |
|---|---|---|---|---|
| as copied | 3875 ms | 8747 ms | 6283 ms | 3421 ms |
| after `bd gc --skip-decay` | 1798 ms | 3782 ms | 2620 ms | 1587 ms |

Interleaved, one loop, after GC: `bd version` (opens no database) 0.94-1.16 s; a hello-world Go exe 0.13-0.33 s;
update with auto-commit on 1.39-2.14 s, with `--dolt-auto-commit batch` 1.16-2.11 s (saves about 0.2 s and leaves the
change uncommitted until `bd dolt commit`: not worth it).

### Where the time goes
- CPU profile of one slow `show` (9.7 s): 4.7 s inside a single `CreateFile` while Dolt opens its storage. The Dolt
  journal file was 36 MB and is rewritten by every write; with Windows Defender real-time protection on, the file is
  scanned again on every open. `bd gc --skip-decay` folded the journal into a 12 MB immutable table file (36.2 MB ->
  12.4 MB, 1.7 s, no history lost). That halved every call.
- What is left is process start: `bd version` still takes about 1 s. Of that: Go package init 0.1-0.5 s, three `git`
  child processes 0.25-0.3 s, and loading the 150 MB exe.
- Embedded mode serialises processes: three concurrent `comments add` all succeeded, in 2.8 / 3.5 / 4.4 s (they queue
  on the lock).

### Routes without source changes
- Server / proxied-server / shared-server modes and `bd serve` all need the standalone `dolt` binary, and would not
  reach 0.5 s anyway: the client is still a 1 s program start. `bd serve` refuses embedded mode outright.
- `bd gc --skip-decay --force`: the one setting-level win (2x). The journal grows again with writes: run it from the
  sync loop (e.g. once an hour, inside the sync's own turn; with embedded mode a concurrent call just waits).
- An antivirus exclusion for the tracker folder would remove the per-open scan. A security setting: the machine
  owner's decision only; not done and not proposed as a default.

### Proposed source change (needed for < 0.5 s)
A resident process plus a tiny client:
- `bd local serve` (in bd): holds the embedded store open, listens on 127.0.0.1 with a random port and a token, both in
  a file under `.beads/` (no fixed port). Requests are handled one at a time: the command tree is re-run in-process
  with all flags reset, stdout/stderr captured, exit code returned. Only the hot verbs run in-process (show, list,
  ready, update, comments add, close, create, heartbeat, reclaim, label, dep, `local ...`); for any other verb the
  serve process closes its store and the client runs bd directly. Exits after 15 min idle.
- A separate small client program (stdlib only, about 2 MB, starts in about 0.15 s). It sends argv, cwd, BEADS_ACTOR
  and stdin; if no serve process answers within 200 ms it starts one detached and runs bd directly for this call
  (fall back, never fail). Nothing has to be started at boot.
- The wrappers call the client instead of bd. Everything that writes must go through the wrappers.
- Expected: 0.2-0.4 s per hot call. Not yet measured.

## Design of the fork (profile-driven)
1. Package `internal/local`, a LEAF: imports only stdlib, yaml and `internal/types`, so upstream packages may call it
   without cycles. Files: profile (load + validate `.beads/local.yaml`, `schema:` number, refuses a newer one), key
   (action key: match, owner lookup, migration plan), lease (policy values), version ("Beads Local X.Y.Z (on Beads
   1.3.4)"). Commands: one file per subcommand of `bd local`. Tests on a made-up project ("sample", key pattern
   `^T-[0-9]+$`, two invented machines). No real project's data anywhere in source or fixtures.
2. Hooks in upstream files (each a few lines calling into `local`; listed so an upstream merge knows where to look):
   - cmd/bd/main.go PersistentPreRun: load the profile once (no profile = stock Beads behaviour everywhere).
   - cmd/bd/version.go: the Beads Local version line.
   - internal/utils/id_parser.go resolvePartialID: an input matching the profile's key pattern resolves to its owner.
   - cmd/bd/create.go, list.go, update.go: `--action <key>`.
   - internal/storage/issueops/update.go (+ its proxied twin internal/storage/domain/db/issue.go): arm a lease when an
     update makes or moves an in_progress claim, if the profile says so.
   - internal/storage/issueops/lease.go: TTL default from the profile; reclaim also takes unleased in_progress rows.
   - cmd/bd/heartbeat.go `--for <assignee>` (repeatable); cmd/bd/reclaim.go `--include-unleased`.
3. Profile keys: `schema: 1`; `project: {name, title}`; `key: {name: action, pattern: '^A[0-9]+$', title_prefix:
   '{key}: ', field: external_ref}`; `leases: {arm_on_update: true, ttl: 10m, reclaim_unleased: true, grace: 20m}`;
   later: `register: {path, format}`, `machines: {env_glob, ...}`, `commands: {prove, prove_diff, branch_check, cut,
   window_checks}`, `pipeline: {states, lead_only}`, `data_classes`, `dashboard: {out, tabs}`, `maintenance: {gc_every}`.
4. Schema: NO change to the Dolt schema. The key lives in `external_ref`; children are Beads' own parent-child edges.
   Later records (rules, lessons, handover notes, job records, pipeline evidence) are issues of custom types with
   custom statuses and their fields in the issue's metadata JSON: Beads' own extension points, nothing to merge against
   upstream migrations. Every data migration prints its plan first, writes a dated backup, runs in one transaction,
   and is idempotent.

## Goal 2: the action number as a real key (design)
Today several issues can carry one action number in their title; the scripts treat the OLDEST as the action's own
issue (`apply.py`, `reconcile.py`, `settle.py`). In the fork:
- Owner: the issue whose `external_ref` is the key. At most one per key. Children: a `parent-child` dependency to it.
- Resolution at one choke point (`resolvePartialID`): one hit -> its id; none -> "no issue owns <key>"; several ->
  ambiguous error listing them. Every command that resolves ids gets it for free.
- `bd create --action <key>`: if an owner exists the new issue becomes its child; if none it becomes the owner.
  `bd list --action <key>`: owner + children. Uniqueness enforced on create/update.
- Migration: groups issues by title prefix; the oldest is the owner; the others become its children. One process and
  one transaction (hundreds of separate CLI calls would take minutes).

## Goal 3: "in progress" = a live worker (design)
What exists upstream: leases in a node-local, never-committed table (TTL 5 min), `bd heartbeat <id>` (owner only),
`bd reclaim` (grace 2x TTL). Upstream deliberately does NOT arm a lease on a generic update, and reclaim inner-joins
the leases table, so in_progress issues without a lease row (all hand-set ones) are invisible to reclaim.
Changes, all behind config keys so stock behaviour stays the default:
- arm on update: when an update leaves the issue in_progress with a new holder, arm a lease for the assignee.
- `bd heartbeat --for <assignee>` (repeatable): a supervisor heartbeat for the jobs it knows are alive, one process.
- reclaim of unleased: also take in_progress issues with no lease row whose start/update time is before the cutoff.
- a TTL config key so the TTL can exceed the slowest machine's refresh (proposed: ttl 10m, sync every 3 min, grace 20m).
- `settle.py` after this: its "stale claim back to open" part is replaced by heartbeat for the jobs in running.tsv
  followed by reclaim; what stays is reading running.tsv.
- Today (built, no fork): `scripts/stage.py` applies one rule (`stagerule.py`, docs/DESIGN.md section 2a) to every open
  action's own issue each round: `in_progress` and the assignee exactly while a live job holds it, plus one `stage-*`
  label and a note per change; `settle.py` does the "back to open" part for every other issue. Cost: each write is one
  CLI call of 2-4 s, hence its per-round cap (BL_STAGE_CAP calls, BL_STAGE_SECS seconds; the rest waits a round). One
  `bd update` taking several ids batches first labellings. In the fork the stage would be one in-process pass.

## Goal 4: federation (report only)
Beads federation = Dolt remotes per replica. It could replace queue-and-copy in a hub-and-spoke shape. Costs: bd must
run on every machine, every machine syncs on a timer, conflicts are cell-level and need a strategy, leases stay per
machine. Today's link (`remote/`) needs nothing installed on a worker but Node. Recommendation: keep the
queue-and-copy link; revisit when bd runs on those machines anyway.

## Build (unmodified, proven)
- C compiler used: WinLibs GCC 16.2.0 (POSIX threads) + MinGW-w64 14.0.0 UCRT, release 3, zip from
  https://github.com/brechtsanders/winlibs_mingw/releases (check the release's own .sha256 before unpacking),
  unpacked to `<tracker>\tools\winlibs\mingw64`. Used only through PATH/CC inside `bin/build-local.ps1`.
- Go modules: `go mod download` once with GOPROXY=https://proxy.golang.org and the checksum database on, module cache
  in `<tracker>\tools`. Builds then run with GOPROXY=off.
- Build: CGO_ENABLED=1, `-tags gms_pure_go`, `-p 4`, BelowNormal priority, ldflags as the upstream release.
- An exe built this way from 7ef2fd05e took about 45 min on a busy 8-core PC (Idle priority starved it: 24 s CPU in
  15 min), is about 157 MB, prints the same `bd version` line, and gave byte-identical output to the released exe on
  10 read commands; a create/claim/comment/close by the built exe read back correctly with the released one.

## What trial builds of the design taught us (none of it is shipped)
- A missing or malformed profile must warn and run stock behaviour; only a NEWER profile version may refuse. The first
  trial stopped every store command on a bad profile.
- The wrappers redirect the user profile into the tracker folder, so a registry of projects kept under the user's
  config folder is per tracker, not shared: "one install, many projects" needs an explicit shared location.
- Profile keys of later features must be optional per feature, or a project without a "cut" step cannot have a valid
  profile.
- Tests that run `bd init` in a temp folder must run where no parent folder holds a `.beads`, or they find it.
- A plain `bd update --external-ref <key>` on a second issue bypasses key uniqueness; only a check reports it afterwards.
- Records kept as pinned wisps survive gc/prune/purge, but the wisps table is ignored by Dolt commits: such records
  are in no commit, no push and no backup. Records that must travel need another home.
- Memory-type records show up in `bd list --all --json` (which the scripts read) unless their types are registered as
  infra types.
- A Unix-only liveness check (`syscall.Kill`) does not build on Windows; remote commands quoted for a POSIX shell are
  not safe for a Windows ssh target (cmd.exe ignores single quotes).
- A job-start command must launch first and record after, or a failed launch leaves the issue assigned and in progress.
