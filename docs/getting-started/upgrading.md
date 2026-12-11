---
title: Upgrading
description: Upgrade the bd binary, refresh git hooks, run schema migrations, and handle remote-backed and cross-era databases
---

How to upgrade bd and keep your projects in sync.

## Checking for Updates

```bash
# Current version
bd version

# What changed since the version you were running — the delta, not the archive
bd upgrade review
bd upgrade review --json  # Machine-readable

# The full release history (large; every version bd knows about)
bd info --whats-new
```

## Short Version

1. With your current `bd`, sync remote-backed databases before installing the
   new binary:
   `bd dolt pull`
   `bd dolt commit`
   `bd dolt push`
2. Back up **with that same current binary**, before installing:
   `bd export --all -o .beads/backup/pre-migrate-$(date +%Y%m%d).jsonl`
3. Upgrade using the command that matches your install method.
4. After upgrading:
   `bd upgrade review`
   `bd hooks install`
   `bd version`
5. If crossing a schema migration on a remote-backed database, only the
   designated migrator runs:
   `bd migrate schema`
   `bd dolt push`

Other clones must not migrate independently. After the migrator pushes, each
other clone runs `bd dolt pull` with its current binary, then installs the new
one. A clone that already has the new binary adopts the migrated database by
moving its local database aside and running `bd bootstrap`; `bd bootstrap` on
its own leaves an existing database untouched. The full procedure is below.

## Upgrading

Use the command that matches your install method.

| Install method | Platforms | Command |
|---|---|---|
| Quick install script | macOS, Linux, FreeBSD | `curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh \| bash` |
| PowerShell installer | Windows | `irm https://raw.githubusercontent.com/gastownhall/beads/main/install.ps1 \| iex` |
| Homebrew | macOS, Linux | `brew upgrade beads` |
| go install (server-mode only) | macOS, Linux, FreeBSD, Windows | `CGO_ENABLED=0 go install github.com/steveyegge/beads/cmd/bd@latest` |
| go install (embedded-capable) | macOS, Linux, Windows | `CGO_ENABLED=1 GOFLAGS=-tags=gms_pure_go go install github.com/steveyegge/beads/cmd/bd@latest` |
| npm | macOS, Linux, Windows | `npm update -g @beads/bd` |
| bun | macOS, Linux, Windows | `bun install -g --trust @beads/bd` |
| From source (Unix shell) | macOS, Linux, FreeBSD | `git pull && make build` |

### Quick install script (macOS/Linux/FreeBSD)

```bash
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

### PowerShell installer (Windows)

```pwsh
irm https://raw.githubusercontent.com/gastownhall/beads/main/install.ps1 | iex
```

### Homebrew

```bash
brew upgrade beads
```

{/* Canonical Homebrew tap-migration snippet. The installation page links
    here; keep the two in sync. */}
If you still have the old tap formula installed as `bd`, switch to the
Homebrew core formula:

```bash
brew uninstall bd
brew untap gastownhall/beads 2>/dev/null || true
brew untap steveyegge/beads 2>/dev/null || true
brew install beads
```

### go install

```bash
# Server-mode only
CGO_ENABLED=0 go install github.com/steveyegge/beads/cmd/bd@latest

# Embedded-capable
CGO_ENABLED=1 GOFLAGS=-tags=gms_pure_go go install github.com/steveyegge/beads/cmd/bd@latest
```

### From Source

```bash
cd beads
git pull
make build
sudo mv bd /usr/local/bin/
```

## After Upgrading

**Important:** After upgrading, update your hooks:

```bash
# 1. Check what changed
bd info --whats-new

# 2. Update git hooks to match new version
bd hooks install

# 3. Check for any outdated hooks
bd info  # Shows warnings if hooks are outdated

# 4. If using Dolt backend, restart the server
bd dolt stop && bd dolt start
```

**Why update hooks?** Git hooks are versioned with bd. Outdated hooks may miss export refresh, legacy fallback, or safety fixes.

## Database Migrations

After major upgrades, check for database migrations:

```bash
# Inspect migration plan (AI agents)
bd migrate --inspect --json

# Preview migration changes
bd migrate --dry-run

# Apply migrations
bd migrate schema

# Migrate and clean up old files
bd migrate --yes
```

### Upgrading to 1.3.0

A 1.2.2 or 1.1.x database sits at schema v53, and 1.3.0 knows v66. That is more
than a routine upgrade: 1.2.2 was a recovery release that shipped the 1.1 code
under a higher version number, so there is a release line's worth of schema
between the two.

#### Back up first, with the binary you have now

Do this **before** you install 1.3.0. Under the new binary, `bd export` triggers
the migration before it exports, so a snapshot taken afterwards is a
post-migration snapshot and cannot protect you against the migration going
wrong. The same ordering rule as the section below applies: do all syncing with
your **current** binary, since once 1.3.0 is installed the pending-migration
gate refuses `bd dolt push` and `bd dolt pull` too.

```bash
# with your CURRENT bd:
bd dolt push                                                   # remote-backed stores only
bd export --all -o .beads/backup/pre-1.3.0-$(date +%Y%m%d).jsonl
```

For a Dolt-native snapshot that keeps history and config, configure a
destination and sync it. Bare `bd backup` takes no backup — it is a command
group that prints help and exits 0:

```bash
bd backup init <path-or-dolthub-url>   # once, to configure a destination
bd backup sync                         # take the snapshot
```

#### What the migration looks like

On an embedded or local store, the first command you run after installing
applies the whole set, in place. (A shared `dolt sql-server` is never
auto-migrated — see [Shared servers](#shared-servers) below.) The main series
runs 0054 → 0066 (13 migrations), and then the clone-local series runs through
the same printer with its own numbering, 0012 → 0026 — so it is about
**28 migrations**, and the counter visibly restarts partway through:

```
Applying migration 0065: widen_wisp_comments_text…
Applying migration 0066: add_events_journal_actor…
Applying migration 0012: create_leases…      ← clone-local series, not a restart
```

A counter jumping backwards looks exactly like a loop. It is not one — let it
finish. Expect the run to take noticeably longer than the commands after it
(two passes rewrite rows rather than reshaping tables). It is crash-resumable
and picks up where it left off.

Those lines go to stderr, and only when stderr is a terminal, so a piped or CI
upgrade prints nothing at all. Silence there is not a stall either.

#### Repair blocked flags after migrating

Migration 0059 recomputed each issue's `is_blocked` flag, the flag `bd ready`
trusts, with a recursive query that some Dolt engines evaluate wrongly
([dolthub/dolt#11886](https://github.com/dolthub/dolt/issues/11886)). A
database that crossed 0059 on such an engine can mark issues blocked that are
not, which drops them out of `bd ready` without any error, or leave a blocked
issue ready ([#7037](https://github.com/gastownhall/beads/issues/7037)). It
happens on a Dolt server older than 2.4.0, and the embedded engine of `bd`
releases that link Dolt older than 2.4.0 (every release through v1.3.x) is
likely affected too. Upgrading bd does not fix these rows by itself, because
0059 never runs again.

**Releases after v1.3.4** repair them automatically. The schema migration
(migration 0075, applied with your consent like any other) records that a
repair is owed, and the clone-local step that follows recomputes every flag
from the dependency graph and commits issues, dependencies and metadata in
one commit labeled `schema: repair is_blocked flags left by 0059
(gastownhall/beads#7037)`. bd prints:

```
Recomputing is_blocked for every issue and wisp (gastownhall/beads#7037)…
  flipped 3 is_blocked flag(s)
```

- **Unfinished repairs finish on the next open, with no new consent.** When
  the owed repair is committed but its repair commit is not (a pass killed
  partway, or a pull of a peer's migration step without its repair commit),
  the next `bd` command that migrates finishes it without a prompt or
  `BD_ALLOW_MIGRATE`: it completes an upgrade someone already consented to
  and changes no schema. In embedded mode that is the next command,
  including a read; in server mode a read does not migrate, so the next
  command that writes finishes it. A database still missing a schema
  migration needs consent as usual, and an open with nothing owed does not
  repeat the repair. If issues, dependencies or metadata hold uncommitted
  changes, bd refuses before it writes; commit them with `bd dolt commit`
  and rerun. A pass killed during the recompute leaves such changes of its
  own, the flags it had already corrected: until one `bd dolt commit`,
  commands that write refuse and embedded reads warn and skip the repair,
  and the open after that commit finishes it.
- **One clone repairs; the others pull it.** The repair commit replicates.
  A clone that pulls it does not recompute its issues again.
- **Wisps are clone-local.** Wisps are never committed, so each clone
  recomputes its own wisps once (`Recomputed is_blocked for local wisps
  (gastownhall/beads#7037): flipped N flag(s)`) against the issues it has.
  A wisp that blocks an issue, or an issue blocked only through this
  clone's wisps, may still be stale on a clone that pulled the repair
  instead of making it: run `bd recompute-blocked` there.
- **The repair does not write to the mutation journal.** It writes no
  journal rows and advances no journal sequence, so a consumer that follows
  only the journal does not see the corrected flags. Such consumers must
  refresh their readiness snapshot (for example, rerun `bd ready`) after
  this upgrade. `bd recompute-blocked` still journals its flips.
- **The count is flag flips, not a count of rows 0059 broke.** It sums
  the flips of every pass of the recompute, so a row whose correction
  cascades can count more than once, and a flag left stale by any other
  cause (a skipped post-pull recompute, a conflict resolved by hand) is
  corrected and counted too.

**With v1.3.4 or earlier**, run `bd recompute-blocked --json` once in each
database, and in each clone that has wisps. It recomputes every flag from the
dependency graph and commits the result, so it is safe on any database and
changes nothing where the flags already agree. It works in embedded, server
and proxied-server mode, so run it even where `bd doctor` cannot check blocked
state. Like the count above, its `"rows_corrected"` counts flags it changed,
whatever left them stale.

#### If a migration stops on a value it cannot read

A database written under an older Dolt can hold values the new engine cannot
decode. A migration that hits one stops and bd refuses with `stopped: a stored
value could not be read`, naming the migration and the engine symptom. Make no
further writes, preserve a full copy of the store, and follow
[Schema-Encoding Drift](/recovery/schema-encoding-drift). If a later run
reports `pending schema migrations alter pre-existing dirty tables` instead,
do not run the `bd dolt commit` it suggests: those tables hold the stopped
migration's partial changes.

#### Upgrade every client that shares a store, together

A bd binary refuses a database migrated past the schema it knows, rather than
proceeding blind. One machine upgrading takes the shared store forward and every
client still on 1.2.2 stops working. Check for a second binary earlier in your
`PATH` with `which -a bd`, and restart any long-running `bd serve` — noting that
`bd --readonly serve` is now refused outright, so a server scripted with that
flag will not come back up until you drop it.

If the store is a shared `dolt sql-server` rather than a local one, follow
[Shared servers](#shared-servers) below: 1.3.0 will not migrate it without
explicit consent, precisely so the fleet upgrade can come first.

If you need to go back, the rollback is a schema-cursor rollback rather than a
downgrade of the data — see
[Accidental v1.2.1 Release](/recovery/accidental-1-2-1-release), whose
procedure is the same for any cursor rollback even though its worked example is
that release.

Once you are on the new binary, `bd upgrade review` prints exactly the changes
between the version you were running and this one. Several commands changed
defaults, so read it before your first session.

### Remote-backed databases and multiple clones

`bd` refuses to silently apply pending schema migrations to a database that has
a Dolt remote configured. Migrating more than one clone of a shared remote
independently forks the schema, after which `bd dolt pull` can no longer merge —
the break is silent and, across a primary-key-reshaping migration, unrecoverable
([#4259](https://github.com/gastownhall/beads/issues/4259)). The supported flow
is: one machine migrates and publishes; every other clone takes the migrated
database from the remote instead of migrating its own.

This applies to **every** upgrade that crosses a pending migration on a
remote-backed database — the same procedure whether you are moving to a
prerelease or to a stable release.

The gate is **state-aware by default**
([#4516](https://github.com/gastownhall/beads/issues/4516)): before blocking,
`bd` consults the remote's *cached* schema state and

- **auto-migrates** when the remote is at the same schema version as this
  clone — no one has migrated yet, so this clone is a safe first-mover
  (concurrent first-movers converge to identical tables). It reminds you to
  `bd dolt push` afterwards. This applies to embedded mode only: a shared
  server always stops for consent, because migrating it changes the schema
  every connected client sees (see [Shared servers](#shared-servers) below).
- **stops and directs you to adopt** (`bd bootstrap`) when the remote has
  already been migrated by another clone. On a clone that already has a local
  database, `bd bootstrap` by itself reports `Nothing to do.` and changes
  nothing; adopt with the steps under *Multiple clones sharing one remote*
  below.
- **stops for a human decision** when this clone and the remote applied
  different content for the same migration (a genuine fork), or when the
  remote's schema state cannot be read from the cached ref.

Set `BD_SMART_GATE=0` to opt out and make the gate block unconditionally.
The recipes below are the explicit path and work the same in either mode.

**Important ordering:** once the new binary is installed, a database with
pending migrations is gated on **every** open — `bd dolt push` and `bd dolt
pull` are refused too, not just `bd migrate`. So do all syncing with your
**current** binary, *before* you install the new one.

There is one exception, and the gate names it when it applies: if the stop is
the *data-behind* one — this clone is level with the remote on schema but is
missing commits it has not pulled — then `bd dolt pull` is the remedy and is
allowed through, because migrating before that pull is what wedges the clone.
A proxied-server workspace refuses `bd dolt pull` outright, so there the pull
runs on the server host instead. See
[Clone behind the remote](#clone-behind-the-remote). Every other
pending-migration refusal still blocks the pull, so the ordering rule above is
what to plan for.

**Back up before you migrate.** Schema migrations assume the database matches
the shape the previous migrations left behind; real databases sometimes drift
(interrupted writes, tooling bugs, very old bootstraps). A JSONL export is
cheap, issue-complete, and importable by any bd version:

```bash
bd export --all -o .beads/backup/pre-migrate-$(date +%Y%m%d).jsonl
```

`bd export` captures issues, not Dolt history or config — for a full snapshot
also copy the `.beads` directory (or `dolt backup` in server mode) while no
`bd` command is running.

**Single clone (including a solo user with a remote):**

```bash
bd dolt push                              # 1. CURRENT binary: publish all local work
bd export --all -o .beads/backup/pre-migrate.jsonl   # 2. backup (see above)
# 3. install the new binary (see Upgrading above)
bd migrate schema                         # 4. migrate as the designated migrator
bd dolt push                              # 5. publish the migrated schema
bd version                                # 6. confirm the new version is active
```

If `bd`'s remote-migrate gate blocks the run, it prints the available options —
migrating here as the designated migrator, adopting the remote's already-migrated
database, or recovering a fork — and asks for an explicit operator decision.
Follow the guidance it prints.

For scripted or CI upgrades where nobody reads the output, run
`bd migrate schema` as an explicit step in exactly one job, never in all of
them. If the gate blocks a run it prints both the available options and the
scripted override that fits the situation.

**Multiple clones sharing one remote:**

```bash
# 1. With your CURRENT (old) binary, on EVERY clone: get in sync, commit and
#    publish all work, and back up, then stop editing until the upgrade is
#    done. If the push is rejected because another clone pushed first, run
#    the first three commands again.
bd dolt pull
bd dolt commit
bd dolt push
mkdir -p .beads/backup
bd export --all -o .beads/backup/pre-migrate.jsonl

# 2. Designated migrator ONLY, once every other clone has finished step 1:
#    run step 1's pull, commit and push once more with the CURRENT binary,
#    then install the new binary, migrate and publish.
bd migrate schema
bd dolt push

# 3. Every OTHER clone, after the migrator has pushed: pull the migrated
#    database while still on the CURRENT binary, then install the new binary.
bd dolt pull
bd version                    # after installing: confirm the new version
```

The pull in step 3 brings the migrated schema down with the data, so the new
binary finds nothing to migrate and the clone keeps its local state. Between
that pull and the install, the old binary refuses the database (it is now
newer than the schema the old binary knows), so install straight away. On the
upgrade to 1.3.0 the clone's earlier `events` audit rows are the exception:
they stop syncing with migration 0062, so after that pull they remain only in
history.

Run `bd dolt commit` in step 1 even on a clone where you wrote nothing, so
that the step 3 pull is a fast-forward: on 1.2.2 a pull that merges can leave
part of the merge uncommitted, and on the upgrade to 1.3.0 that leftover turns
the step 3 pull into a merge that cannot succeed (see
[Pull fails on a clone still on the old release](/recovery/sync-failures#pull-fails-on-a-clone-still-on-the-old-release)).
It prints `Nothing to commit.` when nothing is pending. The migrator syncs
again in step 2 because the gate judges whether a clone is behind from its
last fetch: a migrator that has not fetched since the other clones pushed
migrates as if it were level, and its push is then rejected as a
non-fast-forward. On the upgrade to 1.3.0 that leaves the migrator in
[Merge blocked on the events table (migration 0062)](/recovery/sync-failures#merge-blocked-on-the-events-table-migration-0062).

**A clone that already runs the new binary** cannot take step 3 as written: the
gate refuses `bd dolt pull` while the clone has pending migrations. Adopt the
migrated database by re-cloning it. `bd bootstrap` never replaces an existing
database — run against one, it prints `Database already exists` and
`Nothing to do.` and leaves the clone on the old schema — so move the local
database aside first, then re-apply the step 1 backup:

```bash
mv .beads/embeddeddolt .beads/backup/embeddeddolt.pre-adopt   # embedded mode (the default)
bd bootstrap                                 # clones the migrated database from the remote
bd import .beads/backup/pre-migrate.jsonl    # restores what a re-clone cannot bring
```

The re-clone brings only what the remote has, so the import restores this
clone's clone-local beads (wisps, for example) and anything step 1 did not
push; rows the remote already holds in a newer version are skipped as stale.
The backup has to come from the old binary, as in step 1: on a clone with
pending migrations the new binary's `bd export` fails. Keep the moved-aside
directory until you have checked the result — the old binary can still open
it. In server mode the database lives under `.beads/dolt/` instead; stop the
server and move the database outside `.beads/dolt/` (see
[re-clone-gotchas](/recovery/init-safety#re-clone-gotchas)).

A clone that adopts the migrated database this way, by the pull in step 3 or
by `bd bootstrap`, can start with an empty `events` audit table; see
[Pre-upgrade audit events on adopting clones](#pre-upgrade-audit-events-on-adopting-clones).

If a clone was instead migrated independently and `bd dolt pull` later fails
with `cannot merge because table dependencies has different primary keys in its
common ancestor`, the schema has already forked — follow the recovery playbook:
[the pk-fork-refused runbook](/recovery/init-safety#pk-fork-refused).

<Note>
`bd doctor` includes a migration-content-skew check that flags a forked
schema against the cached remote ref — a useful post-upgrade verification.
It runs in both server and embedded modes.
</Note>

### Pre-upgrade audit events on adopting clones

Since 1.3.0 the `events` audit table (what `bd history <id> --events` shows)
is clone-local: migration 0062 commits the drop of the old versioned table,
and that drop replicates, but the clone-local table that replaces it does not.
Only the clone that ran the migration keeps its rows. Every clone that adopts
the migrated database instead starts with an **empty** `events` table
([#7039](https://github.com/gastownhall/beads/issues/7039)). That covers a
clone that takes the pull in step 3 above, one re-cloned by `bd bootstrap`,
and a fresh clone made after the migration. The old rows are not gone: they
stay in the clone's own Dolt history, just below the drop commit.

**bd v1.4.0 and later** put them back once, on the first open, with no
extra step or consent. bd reads the table as of each commit just before a
drop, adds only the rows the live table is missing, and prints:

```
Restored 42 pre-upgrade audit event(s) from this clone's history (gastownhall/beads#7039).
```

- **Existing rows stay.** Rows already in the table are kept with their ids.
  A row is restored only as many times as history holds it more often than
  the live table does, so a second run adds nothing.
- **Deleted and renamed issues are skipped.** History holds each event
  under the id its issue had at the upgrade, so events of an issue deleted
  or renamed since (`bd rename`, `bd rename-prefix`) are not restored, and
  bd prints `Skipped N pre-upgrade audit event(s) whose issue id no longer
  exists (deleted or renamed).`
- **Restored rows are local.** Like every event since 1.3.0, they are not
  committed and do not replicate; each clone restores its own. New events
  still do not replicate either.
- **Interrupted runs retry.** If the open fails or is killed partway, the
  next open finishes the job without duplicating what was already written.
- **No history, nothing to restore.** A brand-new database, a clone of a
  history that was squashed or expired (see
  [history squash](/recovery/history-squash)), or a shallow clone
  (`dolt clone --depth`) whose history stops at the upgrade has no
  pre-upgrade rows to read; bd completes silently. A `bd backup` taken
  before the upgrade may still hold them.

If bd prints `Warning: could not restore pre-upgrade audit events from
<commit>`, part of that commit's history could not be read (a missing chunk
or Dolt's schema-encoding drift, for example), and the audit history of this
clone is **incomplete**. Unreadable history never blocks an open: bd carries
on, skips what it could not read, and does not try again by itself. Once the
history reads again (after a storage repair, for example), have bd retry by
removing the restore's marker (in embedded mode, while no `bd` command runs);
the next command repeats the restore, which only adds what is still missing:

```bash
# Embedded mode (the default):
cd .beads/embeddeddolt/<db>
dolt sql -q "DELETE FROM ignored_schema_migrations WHERE version >= 31"

# Server mode, from the project directory:
bd sql "DELETE FROM ignored_schema_migrations WHERE version >= 31"
```

The statement also removes the markers of any later clone-local migrations,
which the next command re-applies. Otherwise, recover the rows from a clone
or backup that can read that history and copy them in by hand as shown below.

To recover the rows **with v1.3.4 or earlier**, copy them in by hand with the
[Dolt CLI](https://docs.dolthub.com/cli-reference/cli) while no `bd` command
runs. This is only safe when the live table is still empty and history holds
exactly one drop commit; otherwise install a newer release, which merges the
two without duplicates.

```bash
cd .beads/embeddeddolt/<db>   # server mode: bd dolt stop, then cd .beads/dolt/<db>

# 1. The drop commit (its message is exact) and the commit just before it.
dolt sql -q "SELECT commit_hash FROM dolt_log WHERE message = 'schema: drop versioned events table for ignored-plane flip (bd-red8u)'"
dolt sql -q "SELECT parent_hash FROM dolt_commit_ancestors WHERE commit_hash = '<drop>' AND parent_index = 0"

# 2. How many rows history holds, and confirm the live table is empty (0).
dolt sql -q "SELECT COUNT(*) FROM events AS OF '<parent>'"
dolt sql -q "SELECT COUNT(*) FROM events"

# 3. Copy the rows of issues that still exist.
dolt sql -q "INSERT INTO events (issue_id, event_type, actor, old_value, new_value, comment, created_at, id)
  SELECT issue_id, event_type, actor, old_value, new_value, comment, created_at, id
  FROM events AS OF '<parent>' WHERE issue_id IN (SELECT id FROM issues)"

# 4. Check the count, then a sample issue.
dolt sql -q "SELECT COUNT(*) FROM events"
bd history <id> --events      # server mode: bd dolt start first
```

If the first query finds nothing, the drop commit was rewritten (by a squash
or a rebase, for example) and its message no longer matches; look for the
last commit whose `events` table still has rows with `dolt log` and
`SELECT COUNT(*) FROM events AS OF '<commit>'`, and use that commit as
`<parent>`.

### Clone behind the remote

This is the one pending-migration stop whose remedy is a `bd dolt pull`, and
the one the gate links here rather than to the migrate-or-adopt recipe above.
A proxied-server workspace refuses that pull, so it runs on the server host
instead; the last part of this section covers that case.

It fires when the clone is **level with the remote on schema but behind it in
data** — the remote has commits this clone has not pulled. On schema alone the
clone looks like a safe first-mover, so before
[#6575](https://github.com/gastownhall/beads/issues/6575) the gate let it
migrate; the new schema commits then landed on a history missing those
commits, and once a migration moves a tracked table onto Dolt's ignore plane
every later `bd dolt pull` refuses to merge
([#6368](https://github.com/gastownhall/beads/issues/6368)). The clone can no
longer fetch what it was already behind on.

The remedy is the pull, and nothing else:

```bash
bd dolt pull        # allowed through this stop, unlike other refusals
# then re-run the command that was refused
```

Nothing local is discarded: with no commits of its own the pull is a pure
fast-forward, and if the clone has diverged the pull merges (resolve any
conflicts, or decide them in bulk with `bd dolt pull --strategy ours|theirs`
on embedded storage / `bd conflicts resolve` on a server store). Once there is
nothing left to pull, the clone is the first-mover it looked like and the
migration proceeds on its own.

If the clone already migrated past schema 61 and the pull then refuses with
`local changes would be stomped by merge: events`, see
[Merge blocked on the events table (migration 0062)](/recovery/sync-failures#merge-blocked-on-the-events-table-migration-0062)
before trying anything else. A push from this clone publishes the migrated
history, so every clone still on 1.2.2 or older first publishes its work and
stops writing, as that section describes. Then a plain `bd dolt push` (no
`--force`) shows whether the remote was only behind this clone: if it
succeeds, the next pull has nothing to merge. If the push is rejected as a
non-fast-forward, or the merge stops on an `events` schema conflict instead,
follow that section's steps.

Do **not** force past this stop. `bd migrate --force` applies the migration
while the clone is still behind — precisely the state the stop exists to
prevent — and the `bd dolt push` that would follow is rejected as a
non-fast-forward anyway.

**On a shared server**, the pull is still the first step, but the migration
after it needs explicit consent, because it promotes the schema for every
co-resident client at once (see [Shared servers](#shared-servers)). Confirm
those clients are upgraded, then:

```bash
bd dolt pull                     # first, as above
bd migrate schema --force        # add --global for the shared global database
```

`--force` is the consent form here because this stop always has a remote
configured — the behind-ness is read from the remote-tracking ref — and the
bare `bd migrate schema` consent applies only to a shared database with *no*
remote. It is safe at this point and only at this point: the pull has already
landed the commits the clone was missing.

**In proxied-server mode** the database is shared too, so the same two steps
apply, but they run from two places. The workspace refuses `bd dolt pull`
(`proxy.dolt_pull.unsupported`) and `bd conflicts`, so the pull, and any
conflict resolution it needs, runs where the database lives: on the server
host, from a workspace with direct database access. The consent step can then
be run from the proxied workspace, but only once that pull has landed, and
with the library clients of the proxy's backend stopped (see
[Shared servers](#shared-servers)):

```bash
bd dolt pull                     # on the server host, with direct database access
bd migrate schema --force        # then, from the proxied workspace; restart the clients after
```

Nothing in the proxied workspace enforces that order. It refuses the bare
`bd migrate` and `bd migrate schema` verbs but not `bd migrate schema --force`, and
`BD_ALLOW_REMOTE_MIGRATE=1` grants the same consent to any command. Both are
honored before this stop is reached, so the stop never sees them: run either
one before the pull and it migrates the database while it is still behind.
Do not reach for either to get past the stop.

### Shared servers

A server-mode database is served to every `bd` client connected to that
`dolt sql-server`, so a schema migration is not a local event: it promotes the
schema version for **all** of them at once, and clients still running an older
`bd` refuse the database until they are upgraded too. `bd` therefore never
auto-migrates a shared database on a version bump — with or without a remote
configured, though the two cases consent differently
([#5920](https://github.com/gastownhall/beads/issues/5920)).

Upgrade one server's clients like this:

```bash
# 0. With the bd you have now, back up each database:
#    bd export --all -o backup-$(date +%Y%m%d).jsonl
#    (once a client runs 1.4, its bd export and bd backup are refused until step 2)
# 1. Upgrade bd on every client of the server. Until step 2 an upgraded
#    client cannot write, and coming from bd 1.3.x or older it cannot read
#    issues either (see below): do steps 1-3 in one sitting.
bd version                     # on each client, confirm the new version

# 2. Once, from a workspace already set up against this server: consent.
bd migrate schema              # add --global for the shared global database

# 3. Confirm.
bd doctor
```

Between steps 1 and 2, an upgraded client's writes are refused with the gate's
guidance. Its reads keep working only while the old schema has every column
the new `bd` reads. Coming from bd 1.3.x or older to 1.4, every issue read
fails with `schema version mismatch` until step 2: 1.4 reads `arrival_seq`
(migration 0073), which the old schema lacks, and `BD_IGNORE_SCHEMA_SKEW=1`
does not help. Back up with the old `bd` first, since `bd export` and
`bd backup` are refused too. Nothing is silently promoted, so there is no
deadline, but plan steps 1-3 as one sitting.

That includes a server still at v53 or older (1.1.x, or 1.2.2, the
re-release of the 1.1 line): 1.4 refuses its reads at open with the same
`schema version mismatch` (bd 1.3 failed them later, with
`table not found: leases`;
[#6929](https://github.com/gastownhall/beads/issues/6929)).

**If the shared server also has a Dolt remote**, step 2 is not enough. Two
hazards now apply at once — the co-resident lockout above and the cross-clone
fork of [Remote-backed databases](#remote-backed-databases-and-multiple-clones)
— so `bd` requires the stronger designated-migrator consent it describes:
`bd migrate --force`, from exactly one machine, followed by `bd dolt push`. If
another clone has already migrated and pushed, adopt its database instead of
migrating, as described under
[Remote-backed databases](#remote-backed-databases-and-multiple-clones) —
`bd bootstrap` alone does not replace an existing database. On a shared
server, adopting also promotes the schema for every client of that server, so
step 1 still comes first either way.

In proxied-server mode, which refuses `bd migrate` and `bd dolt push`, the
designated migrator stops every library client connected to the proxy's
backend, runs `bd migrate schema --force` instead, restarts the clients, and
pushes from the server host. That `--force` skips the adopt and pull-first
stops just as `bd migrate --force` does, so run a read command such as
`bd list` first: if it prints one of those stops, follow it instead of
forcing.

<Warning>
Migrating is one-way for the fleet: after step 2, a client still on the older
`bd` refuses the database until it is upgraded. Do step 1 first, and confirm it
— the gate cannot see the other clients' versions and will take your word for
it.
</Warning>

A new client **joining** a server whose schema is behind is refused before its
workspace is written, so there is nothing to run `bd migrate schema` from
there: do step 2 from a client that is already set up, or join and migrate in
one step with `BD_ALLOW_REMOTE_MIGRATE=1 bd init …`.

The same rules apply in **proxied-server mode**, which is a shared server
reached through a local proxy. Four differences worth knowing:

- step 2 is `bd migrate schema --force`. The bare `bd migrate schema` is
  refused (`proxy.migrate.unsupported`), and `BD_ALLOW_REMOTE_MIGRATE=1` does
  not get past that refusal: in this mode opening the store applies the
  migration, which changes the schema underneath every library client
  connected to the proxy's backend, and the proxy does not track those
  clients. Stop them, run the forced command (it prints a reminder to stderr),
  then restart them. With a Dolt remote, that `--force` is also the
  designated-migrator consent described above. Because the bare command is
  refused, it is not a CI check here;
- read commands print the refusal as a warning and keep serving the current
  schema only while it has every column this `bd` reads. Coming from bd 1.3.x
  or older it does not, and they fail with `schema version mismatch` until
  step 2, as in server mode;
- `bd serve` refuses to start against a database with pending migrations,
  because a daemon has no operator to consent for it. Reconcile the schema
  first with step 2, then start the daemon — or, for an unattended service,
  put `BD_ALLOW_REMOTE_MIGRATE=1` in its environment as an explicit, auditable
  standing consent;
- the data-behind stop's remedy, `bd dolt pull`, cannot be run from the
  proxied workspace: run it on the server host first, then consent from the
  proxied workspace (see [Clone behind the remote](#clone-behind-the-remote)).

## Cross-era Upgrades

If you're upgrading from a much older version of bd, inspect the storage layout
and metadata before running the current binary. A `.beads/dolt/` directory alone
does not identify a legacy workspace: supported current server mode uses that
directory too. Current `bd` evaluates explicit server metadata, the presence of
that local root, and the bounded `.local_version` witness together. An explicit
server selection is not overridden by a stale `.beads/embeddeddolt/` repository.

| Storage layout | Upgrade path |
|---|---|
| Current embedded metadata with `.beads/embeddeddolt/` and no explicit server selection | Direct current-era upgrade |
| Explicit server metadata plus `.local_version` from v0.55.4 through v0.62.0, whether or not `.beads/dolt/` exists | Explicit legacy Dolt export/import |
| Explicit server metadata plus `.beads/dolt/` and a witness whose major version is 1 or newer | Normal current server-mode upgrade |
| Explicit server metadata plus `.beads/dolt/` and a missing or pre-v1 witness | Explicit legacy Dolt export/import |
| Explicit server metadata plus `.beads/dolt/` and a witness that is present but unreadable | Normal current server-mode upgrade, with a warning |
| Explicit server metadata without `.beads/dolt/`, and a missing, malformed, or non-historical witness | Normal current server-mode compatibility path |
| `.beads/dolt/` with missing metadata or persisted `dolt_mode` blank/`embedded`, and a missing, pre-v1, or unreadable witness | Explicit legacy Dolt export/import, except for the configured shared-server compatibility path described below |
| `.beads/dolt/` holding anything, with missing metadata or persisted `dolt_mode` blank/`embedded`, a witness whose major version is 1 or newer, and no server selection | Refused until a server is selected: see [Current-era Dolt root without a server selection](#current-era-dolt-root-without-a-server-selection) |
| An empty `.beads/dolt/` with missing metadata or persisted `dolt_mode` blank/`embedded`, and a witness whose major version is 1 or newer | Direct current-era upgrade |
| One `.beads/*.db` file, such as `beads.db` or `vc.db` | Sealed SQLite bridge |

The witness is whatever `bd` held in its own version string when it last touched
the workspace, so it may be a plain release, a release candidate, a build
carrying metadata, or a Go pseudo-version; all of those are read as the version
they name. A witness that is present but unreadable is not treated as a legacy
marker — no pre-v1 `bd` could have written one — so `bd` warns and continues
rather than refusing every command. A *missing* witness stays ambiguous and is
still refused.

Current `bd` refuses recognized historical SQLite and legacy Dolt layouts before
opening storage or rewriting metadata. This is intentional: preserve the source
and complete the matching explicit migration below.

PostgreSQL and MySQL are removed backends, not supported cross-era upgrade
paths. Current `bd` refuses metadata that selects either backend, and the sealed
bridge below accepts SQLite sources only.

### `.beads/embeddeddolt/`: direct upgrade

Upgrade the binary, apply the pending schema migrations, and update the
database metadata:

```bash
bd migrate schema
bd migrate
```

If the project was initialized before `bd init` automatically wired git origin
as the Dolt remote, verify the remote after upgrading:

```bash
bd dolt remote list
```

When the list is empty, fix it on the machine whose local database is
authoritative:

```bash
bd export -o .beads/issues.pre-remote.jsonl   # optional issue audit export
bd dolt remote add origin git+ssh://git@github.com/org/repo.git
bd dolt push
```

Commit the resulting `.beads/config.yaml` change so other clones can run
`bd bootstrap` or `bd dolt pull`.

### Historical Dolt server mode: explicit migration

Do not run current `bd init --force` when `.beads/dolt/` has missing metadata
or persisted `dolt_mode` is blank/`embedded`. Those old embedded layouts are
never current embedded storage. The same explicit path applies when metadata
selects `backend: dolt`, `dolt_mode: server` and `.local_version` records
v0.55.4 through v0.62.0.

First take a native snapshot while every writer is stopped. Restore that
snapshot to a disposable workspace, export it with the verified historical
binary, then import the export into a fresh current project. Keep the original
and snapshot unchanged until the cutover has been reviewed. The SQLite
sealed-copy helper below does not start or manage a Dolt SQL server.

Explicit server metadata with a v0.55.4–v0.62.0 witness is always refused,
including when there is no local `.beads/dolt/` root. When that root does exist,
the guard admits explicit server mode only with a syntactically valid witness
whose major version is 1 or newer; a missing, malformed, or pre-v1 witness fails
closed. Without the local root, a missing, malformed, or non-historical witness
is admitted only as a compatibility layout.

The configured shared-server compatibility path applies only when persisted
metadata is missing or leaves `dolt_mode` blank/`embedded`; it does not override
an explicit server selection with a local root. Compatibility admission cannot
prove that a workspace is modern. If you know it was created by v0.55.4 through
v0.62.0, use this explicit bridge even when its witness was lost or damaged.
Otherwise, follow the normal `bd migrate --dry-run` and `bd migrate schema`
flow for an admitted server workspace.

### Current-era Dolt root without a server selection

A `.beads/dolt/` written by bd 1.0 or newer belongs to a Dolt sql-server: bd
puts data there only for a server workspace. When nothing selects that server
for a run, opening the workspace embedded would start an empty database in
`.beads/embeddeddolt/` beside the root and report no issues, which is what
v1.3.0 and later releases did until this refusal was added. Current `bd`
refuses instead, with `Dolt data root .beads/dolt without a server selection
detected`, and changes nothing.

Pick the remedy that matches how the workspace was used:

- Run with the server selection the workspace was used with:
  `BEADS_DOLT_SERVER_MODE=1`, `BEADS_DOLT_SHARED_SERVER=1`, or
  `BEADS_DOLT_SERVER_HOST` set to a remote host. `BEADS_DOLT_SERVER_HOST` set
  to `127.0.0.1`, `localhost` or `::1`, or a `BEADS_DOLT_SERVER_PORT` alone,
  selects nothing, so a server on this machine needs `BEADS_DOLT_SERVER_MODE=1`
  or `dolt.mode: server`. Check cron jobs, IDE and agent shells, which often
  do not inherit them.
- Persist the selection in `.beads/config.yaml` when `metadata.json` names no
  `dolt_mode`:

  ```yaml
  dolt:
    mode: server          # or: shared-server: true
  ```

- When `metadata.json` says `"dolt_mode": "embedded"`, set it to `"server"`
  instead: metadata outranks `config.yaml`.
- To move to embedded storage, export through the server and import into a
  fresh workspace.
- To discard a root you have checked holds nothing you need, move
  `.beads/dolt/` out of `.beads/`.

An empty `.beads/dolt/` holds nothing to hide and is not refused. Neither is
`bd init --server` over a populated one: the flag is a server selection.

**After v1.3.0 or a later release without this refusal.** Those releases may
already have created `.beads/embeddeddolt/` for such a workspace. Your data is
still in `.beads/dolt/`. Restoring the server selection reaches it again,
because an explicit server selection outranks a stale embedded repository.
Issues written into the empty embedded database while the selection was
missing are not on the server; re-create them there.

### One `.beads/*.db` file: sealed SQLite bridge

The old binary stored data in SQLite. The new binary uses Dolt.

**Recommended: use the sealed-copy bridge** (requires `jq`):

Stop every process that can write the old workspace before starting.
Run this from a source checkout at the exact commit you intend to run; installed
binaries do not include repository scripts. Record that commit with
`git rev-parse HEAD` before executing the script. Download the old `bd` asset
only from the official `gastownhall/beads` release and verify the asset with its
published SHA-256:

```bash
sha256sum -c checksums.txt --ignore-missing
```

On macOS or BSD, use `shasum -a 256` on the downloaded archive and compare
the result with that archive's entry in `checksums.txt`.

```bash
scripts/migrate-legacy-to-current.sh \
  --source /absolute/path/to/old-project \
  --destination /absolute/path/to/old-project-cutover \
  --source-version v0.50.3 \
  --old-bd /absolute/path/to/verified-old-bd \
  --new-bd /absolute/path/to/current-bd \
  --prefix beads
```

For a source older than v0.49.6, also supply an authenticated v0.49.6 binary:

```bash
scripts/migrate-legacy-to-current.sh \
  --source /absolute/path/to/old-project \
  --destination /absolute/path/to/old-project-cutover \
  --source-version v0.17.0 \
  --old-bd /absolute/path/to/verified-old-bd \
  --canonicalizer-bd /absolute/path/to/verified-v0.49.6-bd \
  --new-bd /absolute/path/to/current-bd \
  --prefix beads
```

Verify the historical binary against its official release checksum before
running the bridge. The script verifies each binary's reported version, rejects
Dolt and ambiguous layouts, retains a sealed source copy, and compares the
candidate export with the canonical historical export. Activate the cutover
manually only after reviewing those retained artifacts.

## Troubleshooting Upgrades

### Hooks out of date

```bash
bd hooks install
```

### Database schema changed

```bash
bd migrate --dry-run
bd migrate schema
```

### Unrecognized `dolt_mode`

Commands that open the workspace, and `bd doctor`, refuse before they open
anything:

```text
dolt_mode "proxied-servr" in /path/to/project/.beads/metadata.json is not recognized or supported
by this bd build; the supported modes are "embedded", "server" and
"proxied-server"; no storage database was opened or modified; ...
```

The workspace names a storage mode this `bd` does not know, so `bd` stops
instead of guessing one and opening a different database. No storage database
was opened or modified, and no data directory was created. The case of the value
does not matter (`Server` is `server`); a missing or empty `dolt_mode` still
means the default.

| Cause | Fix |
|---|---|
| A newer `bd` wrote a mode this build does not support | Upgrade every bd that opens this workspace: the one on `PATH`, the one your git hooks run, and the ones in CI and agent tooling. Then retry. |
| A typo or hand edit in `.beads/metadata.json` (or a legacy `.beads/config.json`) | Restore `dolt_mode` to the mode this workspace was initialized with. |

Do not delete the field or switch it to `"embedded"` to get past the error:
that can open a different, empty database while the real issues sit elsewhere.

This is not a root-layout problem: the next section covers a known mode whose
data lives somewhere an older `bd` does not look.

### Older bd fails with `proxieddb: not a directory`

```text
... .beads/proxieddb: not a directory
```

A proxied-server workspace keeps its Dolt data where the current `bd` resolves
it, by default `.beads/dolt`. Older releases defaulted to `.beads/proxieddb`
instead. Run in a workspace the current `bd` set up, such an older `bd` found
nothing there, created a new, empty database and printed `No issues found.`
(or crashed in `bd stats`).

To stop that, the current `bd` places a small regular file named `proxieddb` in
`.beads/`. An older `bd` cannot use a file as its data directory, so it refuses
with `not a directory`. That error means the `bd` that printed it is too old for
this workspace: upgrade every bd that opens it (on `PATH`, in git hooks, in CI
and agent tooling). The file explains itself if you open it; leave it in place.

`bd` writes the file only after it opens a proxied-server workspace with a
managed local server, and only when all of these hold:

- Nothing already exists at `.beads/proxieddb`: no file, directory or symlink.
- `.beads/.gitignore` has `proxieddb` on a line of its own. A `proxieddb/` alone
  is not enough, since it ignores only a directory. `bd doctor` warns when the
  line is missing, and `bd doctor --fix` adds it.
- Git agrees the path is ignored (`git check-ignore`): the workspace is inside a
  Git worktree, the path is not tracked, and no later `!proxieddb` rule
  re-includes it.

A workspace whose proxied server is an external server has no local data
directory, so `bd` writes no file there. A `--dry-run` or `--inspect` preview
writes none either; the next ordinary command does.

What the file does not cover:

- An existing `.beads/proxieddb` directory is not protected or repaired. If an
  older `bd` already created one, that `bd` keeps opening it. The current `bd`
  never reads it, never moves your issues into it, and never deletes a
  proxieddb directory. Upgrading that older `bd` is the fix. Check a directory
  for issues before you remove it by hand.
- A `bd` from before proxied-server mode existed does not look at
  `.beads/proxieddb` at all, so the file cannot stop it. Upgrade it too.

This is not an unrecognized `dolt_mode`: the mode is valid, and only the older
`bd` looks in the wrong place for its data.

### Recovery after upgrade

If you need to restore from a backup:

```bash
bd init
bd backup restore [path] --force
```

Or pull from a Dolt remote:

```bash
bd dolt pull
```
