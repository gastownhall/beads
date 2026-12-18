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

## Short version

1. Stop agents, CI jobs, `bd serve` and other writers. Unset
   `BD_ALLOW_MIGRATE` and `BD_ALLOW_REMOTE_MIGRATE` wherever `bd` runs.
   Either set to `1` can let the first command migrate without asking.
2. Identify the database. With the old binary, check `bd dolt remote list`.
   Even a solo project may have a Dolt remote from Git `origin`. On a
   proxy, check with the server operator. For SQLite or historical Dolt,
   start with [Cross-era upgrades](#cross-era-upgrades).
3. Choose your path **before installing**.

| Your setup | Next step |
| --- | --- |
| Embedded, no remote | [Back up](#back-up-first-with-the-binary-you-have-now), [install](#upgrading), check `bd version` and run `bd migrate schema` once in the project. Then [verify](#after-upgrading). |
| Embedded, with a Dolt remote (even one clone) | [Sync all clones](#sync-before-installing), then [migrate one clone](#remote-backed-databases-and-multiple-clones). |
| Server, including a shared, external or proxied server | If there's a remote, [sync first](#sync-before-installing). Then [coordinate all clients](#shared-servers). |

To postpone, keep using the matching old binary on the unmigrated database.
Agents should [report refusals](/getting-started/agents#when-a-migration-blocks-work)
and leave the decision to the operator. A forced migration also grants consent.

### Sync before installing

For each database with a remote, choose **one** clone to migrate.
Keep everyone else on their old binary. In a proxied workspace, arrange
all pulls, conflict resolution and pushes on the server host with direct
database access. The proxy refuses these commands.

On each clone in turn, use the old binary. Stop on any error.

```bash
bd dolt pull
bd dolt commit
bd dolt push
```

Commit even if you made no edits. A merge on 1.2.2 can leave pending
changes. After the last push, repeat the sequence on the designated
clone so it has everyone's work. Check with teammates because the
migration check uses cached remote state.

[Back up](#back-up-first-with-the-binary-you-have-now) each database.
Also run `bd export --all -o ../pre-migrate.jsonl` on each clone with a
unique destination to preserve local-only issues such as wisps.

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

## Remote-backed databases and multiple clones

After [syncing and backing up](#sync-before-installing), [install 1.4.0](#upgrading) on the designated
embedded clone only. If the designated database runs on a server, follow
[Shared servers](#shared-servers) for the migration and push instead.

```bash
bd version
bd migrate schema
```

The migration can finish as the database opens. Even on the first run
you may see this success message.

```text
✓ Schema already at v74
```

If migration failed or was refused, [stop here](/recovery/upgrade).
After a successful migration, publish the new schema.

```bash
bd dolt push
```

Wait for `Push complete.` before switching to the other clones.

On each other embedded clone, run `bd dolt pull` **with the old binary**
after the migrator pushes. Immediately install 1.4.0. Run no other old
commands against the migrated database. [Verify each copy](#after-upgrading).

If a second clone already runs 1.4.0 or migrations have diverged, stop and
[check how to adopt the migration](/recovery/upgrade#another-clone-already-migrated).
Migrating a second clone independently can prevent future merges.

### Clone behind the remote

Pull with direct access before granting consent. If the pull fails,
[resolve the missing commits](/recovery/upgrade#clone-behind-the-remote).
Never force past a pull, adoption or fork warning.

### Pre-upgrade audit events on adopting clones

Since 1.3.0, audit events stay local to each clone. On first open, 1.4.0
restores earlier events from available history. For warnings or missing
events, see [audit recovery](/recovery/upgrade#pre-upgrade-audit-events-on-adopting-clones).

## Shared servers

If an administrator manages your database schema, have them coordinate
this upgrade. Otherwise schedule one maintenance window per database.

**Plan for issue reads to stop.** A 1.3.1 client could still read issues
on some 1.2.x servers. The 1.4.0 client needs a new column (`arrival_seq`)
even to read a 1.3.x database. Keep old clients stopped after migration too.

1. Stop all clients, including library users of a proxy's backend. Complete
   any remote sync and [back up on the server](#back-up-first-with-the-binary-you-have-now).
   For a managed local proxy, run `bd dolt stop` and copy the workspace
   and data directory while idle.
2. Upgrade the `dolt` CLI and all `dolt sql-server` processes to **2.6.0
   or newer**. Restart each server on the new version. For a bd-managed
   server use `bd dolt stop` then `bd dolt start`. For a proxy use only
   `bd dolt stop`. The next command starts the proxy.
3. [Install 1.4.0](#upgrading) on **every client of this database**. Check
   `bd version` and look for stray binaries with `which -a bd` on Unix.
4. With no remote, use one configured workspace to run `bd migrate schema`
   once per database (add `--global` for the global database). With a
   remote, follow the consent checks below before migrating.
5. After a successful migration, publish with `bd dolt push` if there's a
   remote. Use direct database access. [Verify](#after-upgrading) before
   resuming clients.

**With a remote**, confirm the designated database has pulled every
change and no other clone has migrated. If another clone migrated or
the refusal asks you to adopt, resolve a fork or pull first, **stop**
and follow [upgrade recovery](/recovery/upgrade).

Only the designated operator should then run `bd migrate schema`.
If the server requires stronger consent, follow the options in the
refusal for that database. For a proxy with a remote, check the
[1.4.0 operator instructions](https://github.com/gastownhall/beads/blob/v1.4.0/CHANGELOG.md#L176-L192)
first. Keep library clients stopped and publish from the server host.

## Upgrading

Use the command that matches your install method. For Go builds of 1.4.0, use Go 1.27.4 or newer.

| Install method | Platforms | Command |
|---|---|---|
| Homebrew | macOS, Linux | `brew upgrade beads` |
| npm | macOS, Linux, Windows | `npm update -g @beads/bd` |
| bun | macOS, Linux, Windows | `bun install -g --trust @beads/bd` |
| Quick install script | macOS, Linux, FreeBSD | `curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh \| bash` |
| PowerShell installer | Windows | `irm https://raw.githubusercontent.com/gastownhall/beads/main/install.ps1 \| iex` |
| go install (server-mode only) | macOS, Linux, FreeBSD, Windows | `CGO_ENABLED=0 go install github.com/steveyegge/beads/cmd/bd@latest` |
| go install (embedded-capable) | macOS, Linux, Windows | `CGO_ENABLED=1 GOFLAGS=-tags=gms_pure_go go install github.com/steveyegge/beads/cmd/bd@latest` |
| From source (Unix shell) | macOS, Linux, FreeBSD | `make install` from a checkout of `v1.4.0` |

### Homebrew

{/* Canonical Homebrew tap-migration snippet. The installation page links
    here; keep the two in sync. */}
For the current formula, run `brew upgrade beads`. If you still have
the old tap formula installed as `bd`, switch to Homebrew core first.

```bash
brew uninstall bd
brew untap gastownhall/beads 2>/dev/null || true
brew untap steveyegge/beads 2>/dev/null || true
brew install beads
```

## After Upgrading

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
To see what's changed since the last version you used, run `bd upgrade review`
or `bd upgrade review --json` for scripts. If there's no previous version
on record, run `bd info --whats-new` to browse recent changes.

## Database migrations

1.4.0 migrates schema v66 (1.3.x) or v53 (1.2.2 and 1.1.x) to v74 in one
consented run. From 1.2.x or older, review the [1.3.0 breaking changes](https://github.com/gastownhall/beads/releases/tag/v1.3.0)
too. The old cursor rollback procedure cannot undo this migration.

### Checking an upgraded database

#### Repair blocked flags after migrating

Migration 0059 could leave incorrect `is_blocked` values, hiding ready
issues or exposing blocked ones ([#7037](https://github.com/gastownhall/beads/issues/7037)).
The `bd recompute-blocked` step [after upgrading](#after-upgrading)
repairs these flags and commits corrections. Run it once per database
and in each clone with wisps (temporary issues stored only in that clone).
On 1.4.0 and v1.3.4 or earlier, use `bd recompute-blocked --json` to
see the count. It includes flags left stale for any reason.

## Cross-era upgrades

For SQLite, historical Dolt or an uncertain server selection, [identify
the original store](/recovery/legacy-upgrades) before opening it. An
empty embedded database can hide a server configuration problem in 1.4.0.

## Troubleshooting upgrades

If a migration stops on an unreadable value, preserve the whole store and
follow [schema-encoding recovery](/recovery/schema-encoding-drift). Don't
commit partial changes, even if the next command suggests it.

### Recovery after upgrade

Stop clients and preserve the migrated database separately. [Restore the
pre-upgrade backup](/recovery/upgrade#restore-a-backup) before reinstalling
the old binary. Coordinate all clones if the migration reached a remote.
