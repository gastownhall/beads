---
title: Recovery Playbooks
description: Step-by-step recovery for bd init and bd dolt push/pull refusals, including the primary-key fork playbook
---

Last reviewed: 2026-11-10

Freshness source: `cmd/bd/init.go`, `cmd/bd/init_safety.go`,
`cmd/bd/init_safety_test.go`, `cmd/bd/init_safety_help.go`,
`cmd/bd/dolt.go`, and `cmd/bd/dolt_drop_database.go`.

This document lives next to the ADRs and matches the structure of `bd`'s
error messages: each named refusal in `bd init` and `bd dolt push`/`pull`
has a labeled anchor here with step-by-step recovery instructions. The
`bd dolt push`/`pull` fork refusal deep-links its anchor directly; since
[#5310](https://github.com/gastownhall/beads/pull/5310) the `bd init`
refusals point at `bd help init-safety`, which links this document as a
whole — match those by exit code and symptom text.

See also: `bd help init-safety`, and
[ADR 0002 — `bd init` safety invariants](https://github.com/gastownhall/beads/blob/main/engdocs/adr/0002-init-safety-invariants.md).

## Table of contents

- [init-force-refused — `bd init --force`/`--reinit-local` refused because origin has Dolt history](#init-force-refused)
- [init-adoption-refused — `bd init` refused to adopt the Dolt history of a remote derived from git origin](#init-adoption-refused)
- [init-token-missing — a destructive re-init refused because `--destroy-token` is missing or wrong](#init-token-missing)
- [init-local-exists — `bd init --reinit-local` refused because local data already exists](#init-local-exists)
- [init-home-refused — `bd init` refused because the working directory is your home directory](#init-home-refused)
- [init-missing-server-db — `bd init` refused because the configured server-side database is missing](#init-missing-server-db)
- [init-repoint — `bd init` moves a workspace to a different database, or refuses to](#init-repoint)
- [pk-fork-refused — `bd dolt pull`/`push` refused because a table has different primary keys in its common ancestor](#pk-fork-refused)
- [re-clone-gotchas — two gotchas hit during manual re-clone recovery: damaged stores left inside `data_dir`, and a fresh clone missing clone-local tables](#re-clone-gotchas)

---

## init-force-refused

**Exit code:** `10` (`ExitRemoteDivergenceRefused`)

**Symptom**

```
bd init refuses: remote 'origin' already has Dolt history (refs/dolt/data).
  Why: this init mode would create or reuse local history instead of
       adopting the remote. ...
```

**Why this happens**

`bd init --force` (or `--reinit-local`) tells `bd` to bypass the local
data-safety guard, and only that guard: neither flag bypasses this refusal
or the [missing server-side database refusal](#init-missing-server-db).
`bd init --from-jsonl` selects a local JSONL export as the source. But the
remote already has project history. Proceeding would create an orphan local
Dolt branch with no common ancestor on origin. The
next `bd dolt push` would either fail (no common ancestor) or — worse, if
force-pushed — destroy the team's data.

**Recovery paths**

Pick the one that matches your intent.

### 1. You want to adopt the remote's history (most common)

```
bd bootstrap
```

This clones the remote's Dolt database into a fresh local `.beads/`.
Your local state is ignored; the team's history becomes yours.

If you set aside the old `.beads/dolt` instead of deleting it, or `bd list`
fails right after this with `table not found: leases`, see
[re-clone-gotchas](#re-clone-gotchas) below before you do anything else.

### 2. You want to diagnose what went wrong before deciding

```
bd doctor
bd dolt status
```

`bd doctor` walks the local + remote state and names concrete problems.
`bd dolt status` shows the Dolt-level view. Neither modifies anything.

### 3. You intentionally want to overwrite the remote's history (destructive)

This is a cross-boundary operation that affects every collaborator. You
need to pair the local-source init (`--reinit-local` or `--from-jsonl`)
with `--discard-remote`. In interactive mode `bd` will prompt for
confirmation; in non-interactive mode you must supply a `--destroy-token`.
See `bd help init-safety` for the token format.

After `bd init --reinit-local --discard-remote`, your next
`bd dolt push` must be a history-replacing push. Coordinate with your
team before doing this.

---

## init-adoption-refused

**Exit code:** `1`

**Symptom**

```
bd init refuses: git origin already has Dolt history, and bd will not adopt it without consent.

  Derived from git origin: <url>
  ...
```

or, after you answer anything but `y` at the `[y/N]` prompt:

```
bd init stopped: adoption of git origin's Dolt history was declined.
```

**Why this happens**

No Dolt remote was configured (no `--remote`, no `sync.remote`), so `bd init`
derived one from `git origin`, and that remote has Dolt history
(`refs/dolt/data`). Adopting it imports the remote's entire issue history and
project identity, adds it as Dolt remote `origin` and writes `sync.remote`. On
a fork-less clone, `origin` is the upstream project, so `bd init` adopts only
with consent: it asks once when it can, and otherwise refuses.
`--non-interactive` and `--json` are not consent. A decline or a refusal
writes nothing, unless the refusal comes from the late check (origin changed
during init), which says the workspace was scaffolded and no history was
imported.

Consent is bound to the URL it named. `bd init` checks the origin twice:
once before it writes anything, where it may ask, and once after it has
scaffolded the workspace, where it never asks. A `y` at the first check
covers only that URL. If the origin's URL changed in between, or its Dolt
history first appeared after the first check found none (or could not
probe), the second check refuses (exit 1) instead of adopting a remote you
were never shown. Nothing was imported and no remote was wired; re-run with
`--yes` or `--no-adopt`. `--yes` covers any URL. Ctrl-C at the prompt exits
`130`.

**Recovery paths**

### 1. You want the remote's history

```
bd init --yes
```

`--yes` consents ahead of time; `bd init` prints the URL it adopts from
(unless `--quiet`). `bd bootstrap` adopts it too.

### 2. You want a fresh local database

```
bd init --no-adopt
```

or set `BD_NO_REMOTE_ADOPT=1`. `bd` then derives nothing from `git origin`:
no probe, no clone, no Dolt remote and no `sync.remote`. It wins over
`--yes`. Add a remote later with `bd dolt remote add`.

### 3. You want a different remote

```
bd init --remote <url>
```

A remote you name is not derived, so `bd init` adopts its history without
asking. The same holds for a `sync.remote` in `.beads/config.yaml`,
including one committed to the repository you cloned (a plain `bd init` in a
repository with a git origin writes it there): `bd init` adopts from it
without a prompt, even with `--no-adopt`. To start fresh in such a clone,
remove `sync.remote` from `.beads/config.yaml` and run `bd init --no-adopt`.

`--yes` consents to adoption only. It does not bypass the divergence guard
(exit `10`), the destroy-token guard (exit `12`) or the existing-workspace
guard: a plain `bd init` over an initialized workspace still refuses, and
declining the destroy confirmation for existing local data exits `11`.

### 4. The adoption already happened and you want it gone

If an earlier `bd init` (or a bd from before this consent check) already
adopted the origin's history and wired the remote, removing the workspace is
not enough on a server: deleting a workspace's `.beads` directory never
removes its database from a Dolt server (see
[Shared Server Mode](/architecture/dolt#shared-server-mode); in shared-server
mode every project's database lives in the server's data directory). Note
the workspace's database name first: it is `dolt_database` in
`.beads/metadata.json`, and `bd sql 'SHOW DATABASES'` lists every database
the server holds. Remove the workspace's `.beads` directory, then drop the
database explicitly from another workspace on the same server:

```bash
bd dolt drop-database <database-name>          # asks for confirmation
bd dolt drop-database <database-name> --yes    # scripts and agents
```

It refuses the databases no invocation should drop (the server's system
databases, the shared `beads_global`, the workspace's own database, the one
`--database` selects, and test databases, which `bd dolt clean-databases`
owns), and it never purges: the database stays recoverable with
`CALL DOLT_UNDROP('<database-name>')` until the server's dropped databases
are purged. Then re-run `bd init --no-adopt` (or `bd init --remote <url>`)
in the first workspace.

---

## init-token-missing

**Exit code:** `12` (`ExitDestroyTokenMissing`)

**Symptom**

```
bd init refuses: --discard-remote requires an explicit destroy-token in non-interactive mode.
```

Or, re-initializing over existing local issues with no TTY:

```
Refusing to destroy N issues in non-interactive mode.
  See 'bd help init-safety' for the required --destroy-token format.
```

**Why this happens**

You're running non-interactively (CI, agent, piped input) and asked for a
destructive re-init. Destructive operations cannot be authorized silently,
so `bd` requires `--destroy-token` in place of the interactive confirmation
it cannot prompt for.

Both destructive paths need the token, not just the cross-boundary one:

- `--discard-remote`, which would discard the remote's Dolt history.
- plain `--reinit-local` over existing local issues, which would destroy
  them (see [init-local-exists](#init-local-exists)).

**Recovery paths**

### 1. Run interactively

Re-run in a TTY. `bd init --reinit-local --discard-remote` will prompt
you to type the destroy-token at confirmation time.

### 2. Supply the token explicitly (CI/automation)

The token format is `DESTROY-<issue-prefix>`. For a project whose issue
prefix is `bd`:

```
# Destroys local issues only:
bd init --reinit-local --destroy-token=DESTROY-bd

# Also discards the remote's Dolt history:
bd init --reinit-local --discard-remote --destroy-token=DESTROY-bd
```

Automation should template the token from project state, not from error
output. See [ADR 0002 — Invariant 4](https://github.com/gastownhall/beads/blob/main/engdocs/adr/0002-init-safety-invariants.md)
for why the token is never echoed in `bd`'s error messages.

---

## init-local-exists

**Exit code:** `11` (`ExitLocalExistsRefused`) interactively;
`12` (`ExitDestroyTokenMissing`) non-interactively

**Symptom**

Interactive (TTY): you declined the typed `destroy N issues` confirmation.
This is the only path that exits `11`.

```
Type 'destroy N issues' to confirm:
Aborted. Database was NOT modified.
```

Non-interactive (CI, agent, piped input) — note this exits `12`, not `11`:

```
Refusing to destroy N issues in non-interactive mode.
  See 'bd help init-safety' for the required --destroy-token format.
```

**Why this happens**

Local `.beads/` has existing issues. `bd init --reinit-local` (or its
deprecated alias `--force`) would permanently destroy them, so `bd` demands
an explicit confirmation first: the typed prompt in a TTY, and a
`--destroy-token` when there is no TTY. This applies to `--reinit-local` on
its own — `--discard-remote` is not required to trigger it.

A plain `bd init` over an initialized workspace does not reach either code:
the local-safety guard refuses it with an ordinary error before this point.

**Recovery paths**

### 1. Export first, then proceed

```
bd export > issue-export.jsonl

# Interactive: confirm at the typed prompt.
bd init --reinit-local

# Non-interactive: the token stands in for the prompt. Without it this
# re-runs straight back into the exit-12 refusal above.
bd init --reinit-local --destroy-token=DESTROY-<issue-prefix>
```

`issue-export.jsonl` lets you re-import individual issues if needed. It is not
a full database backup; use `bd backup` when the Dolt database is healthy
enough to create a restorable backup before reinitializing.

### 2. Investigate why you hit this

If you did NOT expect `bd init` to be the right command here, run
`bd doctor` first — you may be looking at a server config issue that a
re-init won't fix.

---

## init-home-refused

**Exit code:** `15` (`ExitHomeDirRefused`)

**Symptom**

```
bd init refuses: /Users/you is your home directory, and it is not itself a git repository.
  Why: init sets up the directory it runs in as a project: it runs
       'git init' there unless it finds a repository, and installs agent
       files ...
```

**Why this happens**

`bd init` sets up the directory it runs in as a project: it creates a git
repository there unless it finds one, then writes agent scaffolding next to it:
`CLAUDE.md`, `AGENTS.md`, `.gitignore`, `.claude/`, `.codex/`, `.cursor/`,
`.agents/`. Run in your home directory, that turns everything you own into one
git working tree, and most of those agent files are your agents' user-wide
settings there: `~/.claude/settings.json` is the file Claude Code reads in every
project, so bd's hooks would run everywhere. A project is virtually never the
home directory itself, so `bd init` refuses rather than ask.

The refusal is deliberately narrow. It fires only when **all** of these hold:

- the working directory is exactly your home directory (a subdirectory of home
  is an ordinary project and is never refused);
- your home directory is not itself a git repository — if you deliberately
  track your dotfiles in a repository at your home directory, nothing changes.
  A home that only sits inside some enclosing repository, or a `GIT_DIR`
  inherited from the environment, does not count, because init would still
  write its files into your home;
- you did not name a beads directory yourself by exporting `BEADS_DIR`. A
  `BEADS_DIR` that bd reads from a `.beads/.env` it discovered does not count:
  from your home directory that file is the legacy `~/.beads/.env`.

`--force` and `--reinit-local` do **not** override it. They bypass the local
data-safety guard, which is a different question from "is this the right
directory".

**Recovery paths**

Pick the one that matches your intent.

*You meant to initialize a project.* This is almost always the case — the
working directory was simply not what you thought:

```bash
cd ~/some-project
bd init
```

*You want a beads workspace in a directory you name, without setting up your
home directory as a project.* Name the beads directory explicitly. Its parent
directory has to exist first:

```bash
mkdir -p ~/workspaces/notes
BEADS_DIR=~/workspaces/notes/.beads bd init
```

Note this is a **different** init, not the refused one with the guard lifted.
An explicit `BEADS_DIR` skips the `git init`, and from your home directory
`bd init` also skips the agent files and the `.gitignore` it would otherwise
write there (it prints a note saying so). It also treats your home directory
as outside every repository. If your home sits inside one, such as a dotfiles
or monorepo checkout above it, init installs no hooks in it, records no
`beads.role` there, takes no Dolt remote from its origin, and makes no
bootstrap commit to it. Flags that ask for a change there still make it:
`--stealth` and `--setup-exclude` add their patterns to that repository's
`.git/info/exclude`, the interactive `--contributor` wizard records
`beads.role` in it, and the interactive `--team` wizard can create a sync
branch in it. Your home directory is not set up as
a project; the workspace lives in `~/workspaces/notes`. That is the point, but
it also means you get no agent integration. To install one for every project
on purpose, use the global form of `bd setup`, for example
`bd setup claude --global`.

*You really do want your home directory tracked by git and scaffolded.* Make it
a git repository first, deliberately, and the guard stands aside:

```bash
cd ~
git init
bd init
```

**How to detect this in a script**

The refusal exits `15` and prints to stderr, so branch on the code rather than
the text:

```bash
bd init || case $? in
  15) echo "wrong directory — cd into the project first" ;;
esac
```

---

## init-missing-server-db

**Symptom**

```
⚠ Database "myproject" not found on server at 127.0.0.1:3306 (or the server could not be reached to confirm).
This workspace was already initialized (metadata.json has a project_id from a prior
bd init), so this looks like a recovery situation, not a fresh clone
...
bd init will NOT create an empty database here — that would strand any existing
issue data behind a new, empty database of the same name.
```

**What happened**

This workspace is in server mode and shows evidence of a prior `bd init`:
`.beads/metadata.json` carries a `project_id`, or (under `--reinit-local` or
`--force`) a workspace that predates `project_id` still has a local Dolt data
directory, in which case the message cites that instead of `metadata.json`.
Yet its configured database is not on the server, or the server could not be
reached to confirm.

That is treated as a **recovery** situation, not a fresh clone, and the two are
otherwise indistinguishable from the local filesystem alone: this project's own
database directory is absent either way, because it was never created here or
because it was lost with the local storage. `bd init` used to resolve the
ambiguity by assuming "fresh clone" and creating the database. When the
assumption was wrong, the result was a new, empty database sitting at the name
the real one used to occupy — the 2026-08-11 fleet-wide data loss.

`bd init` now refuses instead, and the refusal is **not** bypassed by
`--force` or `--reinit-local`. Those flags authorize destroying a database
that exists; they do not authorize inventing an empty one where the configured
database has gone missing.

### 1. Find out where the database went (do this first)

```
bd doctor          # check project health
bd dolt status     # inspect Dolt server state
```

A stopped server, a server started on the wrong port, or a wrong `--data-dir`
all present exactly like this — and none of them need a re-init. Fixing the
server brings the data back untouched.

### 2. Restore from an export

```
bd backup restore                  # if a local backup snapshot exists
```

Also check `.beads/backup/` for a JSONL export you can import manually.

### 3. Create a fresh empty database at this name

**Destructive to any unrecovered data.**

Only when you are certain no recoverable data exists:

```
bd init --recreate-missing --prefix myproject
```

`--recreate-missing` is per-invocation only. It is deliberately never implied
by `--force`, `--reinit-local`, a config key, or an environment variable,
because it authorizes the one thing this guard exists to prevent.

The refusal names `--recreate-missing` but does not print this command: it also
fires when the server merely could not be reached, so it sends you through
steps 1 and 2 here instead of handing you a line to paste. See
[ADR 0002 — Invariant 4](https://github.com/gastownhall/beads/blob/main/engdocs/adr/0002-init-safety-invariants.md).

**Limits worth knowing**

Whether a workspace meets this refusal depends on two pieces of local
evidence: whether this project's own database directory
(`<dolt-data-dir>/<database>/.dolt`) exists, and whether `metadata.json`
carries a `project_id` (introduced by GH#2372). With the configured database
missing from the server, or the server unreachable:

| Local Dolt storage | `project_id` | `bd init` | `bd init --reinit-local` / `--force` |
|---|---|---|---|
| This project's database directory present | Either | Refused as already initialized, not by this guard | Not this guard; the ordinary re-init path |
| Data dir present, database directory absent | Present | This refusal | This refusal |
| Data dir present, database directory absent | Absent | Refused as already initialized, not by this guard | This refusal |
| No Dolt data dir | Present | This refusal | This refusal |
| No Dolt data dir | Absent | Proceeds, as for a fresh clone | Proceeds, as for a fresh clone |

Adding `--recreate-missing` lifts every refusal in the last four rows,
including the third row's "already initialized". It changes nothing in the
first row, where this project's database is still on local disk. In
shared-server mode the data dir is machine-global (see below), so the last two
rows rarely apply there.

- `project_id` is also inherited by a **fresh clone**, because
  `.beads/metadata.json` is git-tracked by default. Cloning a beads-managed
  repo whose server-side database does not exist yet therefore meets this
  refusal rather than a plain first init. It fails in the safe direction —
  nothing is created silently, and no existing data can be stranded — and
  `--recreate-missing` above is the supported way through it. This is settled,
  not pending: `engdocs/adr/0004-missing-database-guard-signal.md` records why
  no purely-local signal can replace `project_id` here (absence of local state
  cannot tell "never initialized here" from "initialized here, storage since
  lost"), and why `--recreate-missing` is the permanent resolution path rather
  than a stopgap.
- Server mode only, and shared-server mode counts as server mode — the guard
  tests for *this project's* database directory under the resolved Dolt data
  dir, not for the data dir itself, which in shared mode is the machine-global
  `~/.beads/shared-server/dolt` that is created on demand.
- Proxied-server mode does not reach the `--reinit-local`/`--force` guard —
  the `--proxied-server` dispatch in `runInit` (`cmd/bd/init.go`) returns
  before it. It does reach the plain-init guard, because
  `runInitProxiedServer` calls `checkExistingBeadsData`, so
  **`--recreate-missing` works under `--proxied-server` too**: the flag is
  assigned beside its flag read, upstream of every dispatch in `runInit`.
  Keep it there. It was previously assigned next to the guard it gates, which
  is downstream of the proxied dispatch, and the flag was therefore inert on
  that one route while the refusal still told the operator to pass it.
- `bd bootstrap` has its own separate create path. When the workspace's own
  `metadata.json` selects a Dolt server (the server-mode test workspace
  discovery uses), its init and jsonl-import actions create the database on
  that server (resolved as later commands resolve it) and write nothing to a
  database the server already holds; its restore action refuses in server
  mode before creating anything, and does not restore over a database the
  server already holds. Elsewhere, including shared-server mode named only
  by `dolt.shared-server` in a config.yaml, it uses the embedded store.
- A server-mode `bd init` that fails before its clone or store open succeeds
  now removes the empty data dir it created for itself, so a retry gives the
  same answer as the first run instead of the "Found existing Dolt database"
  refusal (GH#8836). A workspace already stuck with an empty `.beads/dolt/`
  left by an older bd recovers the same way: `rmdir .beads/dolt` (which
  refuses a non-empty dir, so real data cannot be removed by accident),
  then `bd init` again once the server is reachable.

---

## init-repoint

In releases after v1.3.4.

**Symptom**

Proceeding:

```
Repointing this workspace from database A (127.0.0.1:3307) to B (127.0.0.1:3307).
```

Refused:

```
refusing to repoint this workspace from database A (127.0.0.1:3307) to B (127.0.0.1:3307): A exists but could not be read: ...
```

**What happened**

`bd init --database`, `--server-host` or `--server-port` named a database
other than the one this workspace's `metadata.json` records. That is a
repoint: once init records the new database, the old one is no longer
reachable from this workspace. A flag that only restates the recorded value
(a case-only `--database` difference, `localhost` for `127.0.0.1`, or the
workspace's own port while a different `BEADS_DOLT_SERVER_PORT` is exported)
is not a repoint.

A repoint to another server, away from the Dolt server `bd` runs for this
workspace (`bd init --server` without `--external`), also stops that server
once the repoint is confirmed and before init writes anything, as
`bd dolt stop` does:

```
Stopped this workspace's own Dolt server for A (127.0.0.1:41317).
```

Its port file, `.beads/dolt-server.port`, outranks the port init records, so
while it ran the workspace's commands kept using the old database. As with
`bd dolt stop`, uncommitted changes in its databases are committed first, and
the old database stays in `.beads/dolt/`. If the server cannot be stopped,
the repoint is refused (exit 1) and nothing is written. The shared server is
never stopped. An exported `BEADS_DOLT_SERVER_HOST` or
`BEADS_DOLT_SERVER_PORT`, or a `dolt.port` setting, still outranks the
endpoint init records for the commands that see it.

Every guard reads the database the workspace is configured for, never the
target the flags name:

- The database is the name `metadata.json` records. An exported
  `BEADS_DOLT_SERVER_DATABASE` is ignored, as it is by init's own open and
  its metadata write.
- The endpoint is the one `bd` commands in the same environment dial, so an
  exported `BEADS_DOLT_SERVER_HOST` or `BEADS_DOLT_SERVER_PORT` counts.
  `bd init`'s own `--server-host` and `--server-port` count only when they
  restate it. While the workspace's own server is stopped its port is
  unknown, so any `--server-port` names another server, and the count opens
  the workspace's database as its commands do, auto-start included.
- The password is the one kept for that endpoint (`BEADS_DOLT_PASSWORD`, or
  its `[host:port]` entry in the credentials file), never the target's.
- The user and TLS setting are the ones its commands dial with.
  `--server-user` and `--server-tls` apply to it only when the flags leave
  the endpoint where it is.

A plain `bd init` (without `--reinit-local`) naming another database gets
the refusals it would get about the configured database without the flags:
already initialized while that database exists, and
[init-missing-server-db](#init-missing-server-db) while it is missing.

| Configured database | `bd init --reinit-local` / `--force` naming another database |
|---|---|
| Has issues | The [init-local-exists](#init-local-exists) confirmation for that count, under a warning that names both databases: exit `11` or `12` without it |
| Exists with zero issues | Proceeds and prints the notice above |
| Missing from its server, project_id recorded | The [init-missing-server-db](#init-missing-server-db) refusal for the configured database; `--recreate-missing` lets the repoint proceed |
| Exists (its `.dolt` directory, or the server lists it) but cannot be read | Refused with an ordinary error (exit 1). Neither `--recreate-missing` nor `--destroy-token` lifts it, because its issue count is unknown |

`--quiet` suppresses the notice.

**Recovery paths**

For the unreadable case, either repair the configured database and re-run, or
re-initialize it in place (`bd init --reinit-local` without `--database`,
`--server-host` or `--server-port`). If it is genuinely lost, move its
directory aside so it is missing, where
[init-missing-server-db](#init-missing-server-db) applies.

If the workspace's own server could not be stopped, stop it with
`bd dolt stop` (its error says why it was not stopped), then re-run the same
`bd init`.

---

## pk-fork-refused

**Symptom**

```
$ bd dolt pull
Error: ... cannot merge because table dependencies has different primary keys in its common ancestor
```

(or the variant without `in its common ancestor`). `bd` follows the error
with a short version of the recovery recipe below.

**Why this happens**

The two histories being merged disagree about a table's *primary key set* —
not about row contents. Dolt can cell-merge rows, but it refuses outright to
merge a table whose primary key was reshaped differently on each side (or
whose common ancestor had a different primary key than both sides). The
refusal happens before any row conflicts materialize, so `bd dolt pull`'s
conflict auto-resolver never gets a chance to run. **Retrying never helps**:
the histories are permanently un-mergeable.

The usual cause is upgrading `bd` independently on two clones while un-synced
changes existed on both sides, across a release whose schema migrations
reshape a primary key. Concretely: the
[#4259](https://github.com/gastownhall/beads/issues/4259) incident — clones
straddling the `0041`/`0043`/`0050` reshapes of `dependencies` (v1.0.4 →
v1.0.6) hit exactly this on the first post-upgrade pull if both sides had
unpushed dependency edits.

The remote-migrate prevention gate (v1.0.6+) exists to stop this from being
created: it refuses to auto-migrate a remote-backed database and tells you to
designate a single migrator. This playbook is for when the fork already
exists.

**Recovery: bootstrap from one canonical clone**

The forked histories cannot be merged, so one side must be chosen as
canonical and every other clone re-cloned from it. Issue *data* survives via
JSONL export/import; only the un-mergeable Dolt *history* is discarded on the
non-canonical clones.

### 1. Pick the canonical clone

Usually the most complete / most recently active clone. To compare, run on
each clone (read-only):

```
bd stats
bd dolt status
```

### 2. On the canonical clone: upgrade, migrate, force-push

```
bd version                 # confirm the new bd binary
bd doctor                  # sanity-check before publishing
bd dolt push --force       # make the remote authoritative
```

(`bd`'s migration gate may block here; that is exactly the designated-migrator
case the gate is asking about — follow the guidance it prints on the canonical
clone.)

### 3. On EVERY other clone: save local-only work, re-clone, re-apply

```
bd export --all -o /tmp/beads-local.jsonl    # safety net for un-synced work
rm -rf .beads/dolt                           # discard the un-mergeable history
bd bootstrap                                 # re-clone from the remote
bd import /tmp/beads-local.jsonl             # re-apply local-only work
```

`bd import` has upsert semantics: issues that only existed on this clone are
re-created, newer local edits are applied, and rows older than what the
remote already has are skipped. Spot-check with `bd stats` afterwards.

Doing this by hand (moving `.beads/dolt` aside instead of `rm -rf`, or
skipping straight to `bd list`) can hit either of two live gotchas — see
[re-clone-gotchas](#re-clone-gotchas) below.

### Prevention (upgrades across PK-reshaping migrations)

- **Sync before upgrading**: `bd dolt pull`, `bd dolt commit` and
  `bd dolt push` on every clone while all clones still run the *old* version,
  then stop editing. Once the new binary is installed,
  `bd dolt push`/`bd dolt pull` are gated too, so this must happen first. The
  one exception is the *data-behind* stop — a clone level on schema but
  missing commits the remote has — where `bd dolt pull` **is** the remedy and
  is allowed through (a proxied-server workspace refuses it, so there the pull
  runs on the server host); the gate says so when it fires, and
  [Clone behind the remote](/getting-started/upgrading#clone-behind-the-remote)
  has the recipe. Plan for the rule, not the exception.
- **One designated migrator**: upgrade one machine, let it migrate, then
  `bd dolt push`.
- **Every other clone takes the migrated database, does not migrate**: after
  the migrator pushes, each other clone runs `bd dolt pull` while still on the
  *old* binary, then upgrades. Once the new binary is installed that pull is
  *refused* while the clone has pending migrations, and `bd bootstrap` never
  replaces an existing database — on its own it reports `Nothing to do.` — so
  a clone that upgraded first must move its local database aside before
  `bd bootstrap` can re-clone. The recipe is in
  [Remote-backed databases and multiple clones](/getting-started/upgrading#remote-backed-databases-and-multiple-clones).

---

## re-clone-gotchas

Two gotchas hit during a live manual re-clone recovery (issue ga-vrq5pu),
each of which cost real time because the symptom looks nothing like the
cause. Both
apply any time you set aside or replace a Dolt database directory by hand —
during the [pk-fork-refused](#pk-fork-refused) playbook above, the
[init-force-refused](#init-force-refused) `bd bootstrap` path, or any other
manual re-clone.

### Gotcha 1 — a damaged/set-aside store must go OUTSIDE data_dir

**Symptom**

```
root hash doesn't exist: <hash>
```

...printed repeatedly as the Dolt sql-server crash-loops under its
supervisor/watchdog. Nothing in that message mentions a stray directory, so
it does not look like "you left a directory lying around."

**Why this happens**

The sql-server treats *every* subdirectory of its `data_dir` (default
`.beads/dolt/`, overridable via `BEADS_DOLT_DATA_DIR` or the `dolt_data_dir`
field in `metadata.json`) as its own database and tries to load it. If you
move a damaged or superseded database directory aside but leave it *inside*
`data_dir` (for example, renaming `.beads/dolt/mydb` to
`.beads/dolt/mydb.bak` instead of moving it out of `.beads/dolt/`
entirely), the server tries to load the damaged copy too and dies on it —
even though the healthy database sitting right next to it is fine.

Check which mode you are in before you go looking for `data_dir`: in shared
server mode (`BEADS_DOLT_SHARED_SERVER=1`, or the `dolt.shared-server` config
key) it is `~/.beads/shared-server/dolt/` — or `$BEADS_SHARED_SERVER_DIR/dolt/`
— and that takes precedence over both of the per-project knobs above. That is
also where this gotcha bites hardest: one shared `data_dir` holds every
project's database on the machine, so a single stray subdirectory crash-loops
the server for all of them.

**The fix**

When you set a database directory aside by hand, move it *outside*
`data_dir` — e.g. up to `/tmp/` or a sibling of `.beads/`, never to a
sibling path still under `.beads/dolt/`.

Do not wait for an automated repair to do it for you: no `bd doctor --fix`
repair performs this move here. The two that come closest are:

- The **corrupt-manifest repair** renames the damaged database's own
  `.dolt/` directory *in place* — `<data_dir>/<db>/.dolt` →
  `<data_dir>/<db>/.dolt.<ts>.corrupt.backup` — and reinitializes beside
  it, so in the standard `<data_dir>/<db>/` layout the backup is nested
  inside the database directory rather than becoming a new direct child of
  `data_dir`. It also fires only once its scan can prove the store holds no
  recoverable chunk data, so it will not touch the superseded-but-populated
  copy this gotcha is about (`internal/doltserver/manifest_recovery.go`).
- The rename that *does* move a whole `data_dir` to a timestamped sibling
  (`data_dir` → `data_dir.<ts>.corrupt.backup`) belongs to a different
  repair, the database-integrity recovery
  (`cmd/bd/doctor/fix/database_integrity.go`) — and that one refuses
  outright for a repo configured in Dolt server mode, so if the
  crash-looping server is your configured backend it is unavailable too.

Make the move by hand, and make sure it lands outside `data_dir`.

### Gotcha 2 — a fresh clone needs `bd migrate schema`

**Symptom**

```
table not found: leases
```

(or a similar "table not found" error for `wisps`, `events`,
`local_metadata`, or another clone-local table). A supervisor or agent
harness that expects to load session beads right after a fresh clone fails
here.

**Why this happens**

A handful of tables — `leases`, `wisps`, `wisp_*`, `events`, `bd_events_*`,
`local_metadata`, `ignored_schema_migrations`, `repo_mtimes` — are
dolt-ignored, clone-local tables: they exist on a running database but are
deliberately excluded from what `bd dolt push`/`pull`/clone transfers, so a
fresh clone starts without them.

A writable open normally re-materializes them on its own, whether it is
embedded or reaches the database through a server or proxied sql-server: it
runs the schema migration pass, which replays the clone-local ("ignored")
series whenever that series' cursor table is behind — and the cursor table,
`ignored_schema_migrations`, is itself clone-local, so a fresh clone always
qualifies (`internal/storage/schema/schema.go`,
`internal/storage/uow/dolt_sql_provider.go`). Reaching the error above
therefore means the open that hit it was *not* one of those self-healing
opens. The kinds that skip the pass, or only verify, include a deliberately
non-mutating read-only or preview open, a team-server open (it checks the
schema rather than migrating it), the preview-attach path, and any open whose
open-time migration gate refused. Run the migration explicitly to close the
gap.

**The fix**

```
bd migrate schema
```

No `--force` needed. This replays the clone-local tables and prints:

```
✓ Schema already at v<N>
```

**That output is expected and reassuring, not an error** — it means the
*versioned* schema was already current; the clone-local tables have now
been (re)created regardless. Run this once after any fresh clone or
`bd bootstrap`, before relying on `bd list` or any other command that reads
session state.
