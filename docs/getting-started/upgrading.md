---
title: Upgrading
description: Back up before installing Beads 1.4.0, choose who migrates, and verify the result.
---

Upgrading from 1.3.x or earlier? Installing the 1.4.0 binary leaves your
database alone. By default, even `bd ready` and `bd export` refuse an older
database until you consent to the schema change.

<Warning>
**Migration is one-way.** Back up with your current `bd` before installing
1.4.0. Running `bd migrate schema` grants consent without a prompt.
To go back, [restore the backup](#recovery-after-upgrade).
Never run an old client against a migrated database. In proxied-server
mode, 1.3.4 can still read and write it despite what the CLI warning says.
</Warning>

## Checking for Updates

Check `bd version` and the [release notes](https://github.com/gastownhall/beads/releases/tag/v1.4.0).
If you use Gas City, follow the [Gas City 1.5.2 upgrade guide](https://github.com/gastownhall/gascity/releases/tag/v1.5.2)
first. Gas City 1.5.1 and older can't use the migrated database.
Homebrew can upgrade both tools together.

## Short Version

1. Pause agents, CI jobs and other writers. Stop long-running `bd serve`
   processes. Unset `BD_ALLOW_MIGRATE` and `BD_ALLOW_REMOTE_MIGRATE` wherever
   `bd` runs. Either set to `1` can let the first command migrate without asking.
2. With your current `bd`, run `bd dolt remote list` in the project if you
   use embedded mode. Even a solo project can have a Dolt remote from Git
   `origin`. Choose your path below **before installing**.
3. [Back up](#back-up-first-with-the-binary-you-have-now) each database.
   If you sync with a remote, follow the sync and backup order in the table.

| Where your issues live | What to do |
| --- | --- |
| Embedded, no remote | Back up, [install](#upgrading), confirm `bd version`, then run `bd migrate schema` once in the project when ready. |
| Database with a Dolt remote | [Sync all clones first](#remote-backed-databases-and-multiple-clones). One clone migrates and pushes. The others pull with the old CLI before upgrading. |
| Shared, external or proxied Dolt server | [Coordinate all clients](#shared-servers) and migrate once per database. If there's also a remote, both rules apply. |
| Historical SQLite or legacy Dolt workspace | Start with [Cross-era upgrades](#cross-era-upgrades). |

After migrating, [verify each workspace](#after-upgrading). To postpone
the upgrade, keep using the matching old binary on the unmigrated store.

### Back up first, with the binary you have now

For an embedded project, copy the whole `.beads/` directory to a new
location outside the project while no process is using it. For example,
in a Unix shell with a fresh destination, run `cp -R .beads ../beads-before-1.4`.
Keep the copy until you've checked the upgrade.

Alternatively, configure a separate destination once with
`bd backup init <path>` and run `bd backup sync`. Bare `bd backup` prints
help. On a shared or external Dolt server, back up each database on the
server with `dolt backup` before upgrading Dolt.

The automatic backup in `.beads/backup` can be overwritten after migration.
An issue export lacks audit events and Dolt history. Neither is a rollback
point.

## Upgrading

Use the command that matches your install method. For Go builds of 1.4.0, use Go 1.27.4 or newer.

| Install method | Platforms | Command |
|---|---|---|
| Quick install script | macOS, Linux, FreeBSD | `curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh \| bash` |
| PowerShell installer | Windows | `irm https://raw.githubusercontent.com/gastownhall/beads/main/install.ps1 \| iex` |
| Homebrew | macOS, Linux | `brew upgrade beads` |
| go install (server-mode only) | macOS, Linux, FreeBSD, Windows | `CGO_ENABLED=0 go install github.com/steveyegge/beads/cmd/bd@latest` |
| go install (embedded-capable) | macOS, Linux, Windows | `CGO_ENABLED=1 GOFLAGS=-tags=gms_pure_go go install github.com/steveyegge/beads/cmd/bd@latest` |
| npm | macOS, Linux, Windows | `npm update -g @beads/bd` |
| bun | macOS, Linux, Windows | `bun install -g --trust @beads/bd` |
| From source (Unix shell) | macOS, Linux, FreeBSD | `make install` from a checkout of `v1.4.0` |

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

## After Upgrading

A successful `bd migrate schema` can print `Schema already at v74` even
on the first run. The database can reach v74 while the command opens it.
In server mode, if `bd doctor` still reports a 1.3.x version marker, run
bare `bd migrate` once per database to update the marker.

Run these checks in each workspace, then restart services with the new
binary. Skip the hooks step if you don't use Git hooks.

```bash
bd version
bd recompute-blocked
bd hooks install
bd ready
```

Check that the expected issues are ready. Refresh the
[agent integration](/getting-started/ide-setup) you use, such as `bd setup codex`.
See the [release checklist](https://github.com/gastownhall/beads/blob/v1.4.0/CHANGELOG.md)
for settings permissions, credential rotation and persisted protos with gates.
Use `bd info --whats-new` to browse changes after migrating.

## Database Migrations

1.4.0 migrates a 1.3.x database from schema v66 to v74. A 1.2.2 or
1.1.x database can go from v53 to v74 in one consented run. If upgrading
from 1.2.x or older, also read the [1.3.0 breaking changes](https://github.com/gastownhall/beads/releases/tag/v1.3.0).
Follow the 1.4.0 backup and consent steps here. The old schema cursor
rollback procedure cannot undo this upgrade.

**For agents**, a refusal is a decision for the operator. In JSON output,
show them `migrate_consent.options` or `remote_migrate_gate.options`.
Don't run migration commands, add `--force` or set consent variables to
clear the error. A forced migration also grants consent.

### Upgrading to 1.3.0

If you are still targeting 1.3.0, use its
[version-specific instructions](https://github.com/gastownhall/beads/releases/tag/v1.3.0).
If you passed through 1.3.x, check for stale blocked issues after upgrading.

### Checking an upgraded database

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

**On 1.4.0, run `bd recompute-blocked` once per workspace.** This release
ends at schema v74. Only builds that include migration 0075 repair them automatically.

<Accordion title="How the repair works in builds with migration 0075">
Migration 0075 records that a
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

</Accordion>

On 1.4.0 and on **v1.3.4 or earlier**, run `bd recompute-blocked --json` once in each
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

Check for stray binaries with `which -a bd` on Unix. Restart `bd serve`
with 1.4.0 only after migration. If your service uses `bd --readonly serve`,
that combination is refused. Review access controls before enabling writes.

### Remote-backed databases and multiple clones

Choose one clone to migrate and publish the result. Migrating two clones
independently can fork the schema and prevent later merges
([#4259](https://github.com/gastownhall/beads/issues/4259)).
A single clone with a remote follows steps 1 and 2. For a shared or proxied server,
see [Shared servers](#shared-servers) before running any commands.

**1. On every clone, use the old binary.** Stop editing, sync and
[back up the full database](#back-up-first-with-the-binary-you-have-now).
Keep a separate issue export too, for local data such as wisps.

```bash
bd dolt pull
bd dolt commit
bd dolt push
```

After the full backup, export to a fresh file outside the workspace.

```bash
bd export --all -o ../pre-migrate.jsonl
```

Use a different filename for each clone. If the push was rejected because
another clone pushed first, repeat the sync and backup before proceeding.

**2. On the designated clone only**, repeat the pull, commit and push with
the old binary after all other clones finish. The remote check uses cached
state. Once you're up to date, install 1.4.0, then migrate and publish.

```bash
bd migrate schema && bd dolt push
```

If migration stops, don't push. If you're [behind](#clone-behind-the-remote),
pull first. If another clone has migrated, adopt its database. For a fork
or unknown remote state, stop and resolve it with the operator. Never force
a second migration.

**3. On each remaining clone**, after the migrator pushes, run `bd dolt pull`
with the old binary, then immediately install 1.4.0. Run no other old
commands on the migrated store. [Verify each workspace](#after-upgrading).

Run `bd dolt commit` in step 1 even on a clone where you wrote nothing, so
that the step 3 pull is a fast-forward: on 1.2.2 a pull that merges can leave
part of the merge uncommitted, and on the upgrade to 1.3.0 that leftover turns
the step 3 pull into a merge that cannot succeed (see
[Pull fails on a clone still on the old release](/recovery/sync-failures#pull-fails-on-a-clone-still-on-the-old-release)).
It prints `Nothing to commit.` when nothing is pending.

**A clone that already runs the new binary** can refuse the step 3 pull.
If its database is still unmigrated, use its matching old binary for step 3.
Check the local schema and backups first. If unsure, preserve the original
workspace and [bootstrap a fresh clone](/getting-started/sync-setup).
`bd bootstrap` leaves an existing database untouched. A fresh clone brings
only what's on the remote. Check local-only data against the old export
before retiring the original workspace.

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

Resolve any conflicts before continuing. Once the pull succeeds, only the
designated clone should consent with `bd migrate schema` and publish the result.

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

A forced migration or `BD_ALLOW_REMOTE_MIGRATE=1` can bypass the pull-first
check. Confirm the pull succeeded before granting consent.

### Shared servers

For a team server that manages its own schema, ask its administrator to
upgrade the database. For other servers, a migration changes the database
for every connected client at once.
Schedule this as one maintenance window. An upgraded client cannot read
issues on the old schema. An old client may still write to a migrated one.

1. Stop writers and `bd serve`. With a remote, [sync first](#remote-backed-databases-and-multiple-clones).
   [Back up on the server](#back-up-first-with-the-binary-you-have-now).
   For a local managed proxy, stop the proxy with `bd dolt stop` and copy
   the workspace, including its data directory, while nothing uses it.
2. Upgrade the `dolt` CLI and every `dolt sql-server` to **2.6.0 or newer**.
   Restart each server on the new version. For a bd-managed server, use
   `bd dolt stop` then `bd dolt start`. In proxied-server mode, use
   `bd dolt stop` only. The next command starts the proxy.
3. Install 1.4.0 on every client of that database and check `bd version`.
4. From one already configured workspace, run `bd migrate schema` once per
   database (add `--global` for the global database). If there is a remote,
   only the designated migrator may do this. Publish with `bd dolt push`.
5. [Verify each workspace](#after-upgrading) before resuming work.

**With a remote**, if the server requires stronger consent, confirm that
the designated clone is current and no other clone has migrated. Only then
use `bd migrate schema --force`. Never force past an instruction to adopt,
resolve a fork or [pull first](#clone-behind-the-remote).

**In proxied-server mode**, stop library clients of the proxy's backend
before migrating. Run any pulls and pushes on the server host with direct
database access. The proxied workspace refuses them. With a remote, the
designated migrator needs `bd migrate schema --force` under the same
conditions above. Without a remote, use `bd migrate schema`. Restart clients
afterwards.

If another clone already migrated the remote, **stop**. No 1.4.0 command
adopts it in a proxied workspace. See the manual recovery instructions in
the [1.4.0-rc.4 known issues](https://github.com/gastownhall/beads/blob/v1.4.0/CHANGELOG.md#known-issues-1).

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

Start with the [upgrade checklist](#short-version). Check for a remote
before choosing the migration path.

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

Check `bd version` on each client. If the database is older than the CLI,
follow the [upgrade checklist](#short-version). If it is newer, upgrade
the client. Bypassing a schema check cannot supply missing columns.

### Recovery after upgrade

Stop all clients and preserve the migrated database separately. Restore
the pre-upgrade backup **before** reinstalling the old binary.

- For a cold copy, put the saved `.beads/` back in place while nothing is using it.
- For an embedded or bd-managed database saved with `bd backup sync`,
  use 1.4.0 to run `bd backup restore --force <path>`. This overwrites the
  database. Confirm the destination and backup path first.
- Restore shared or external databases on the server.

A remote that already received the migration also holds the new schema.
Coordinate recovery across all clones before syncing again.
