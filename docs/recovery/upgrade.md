---
title: Upgrade recovery
description: Recover a clone that missed a migration, investigate missing audit events or restore a pre-upgrade backup.
---

Stop writers and keep full copies of the local and remote databases.
Check `bd version` on every machine. For an ordinary migration refusal,
use the [upgrade guide](/getting-started/upgrading) first.

## Clone behind the remote

The schemas match but another clone has pushed work this clone lacks.
With direct database access, run `bd dolt pull` and resolve any conflicts
before the designated clone migrates. In a proxied workspace, arrange
the pull on the server host; from bd 1.5.1, a proxied workspace whose Dolt
server bd manages locally runs `bd dolt pull` itself. Forcing migration can strand the missing
commits ([#6368](https://github.com/gastownhall/beads/issues/6368)).

If a pull fails with `local changes would be stomped by merge: events`,
follow [Merge blocked on the events table (migration 0062)](/recovery/sync-failures#merge-blocked-on-the-events-table-migration-0062)
before trying anything else.

## Another clone already migrated

**Proxied workspace?** Stop. From 1.4.0 through 1.5.0, `bd bootstrap` can create a
separate embedded database while leaving the served database unchanged.
Only a managed local proxy with no unpushed work and a confirmed
fast-forward can use the [manual adoption procedure](https://github.com/gastownhall/beads/blob/v1.4.0/CHANGELOG.md#known-issues-1).
From bd 1.5.1, on such a workspace, `bd dolt pull` still does not adopt the
migrated database: it refuses, changing nothing, and prints the manual steps.

**bd 1.5 or later**, on a clone with no unpushed commits and no uncommitted
changes: run `bd dolt pull`. It fetches the remote and fast-forwards this
clone to the migrated database, in embedded and server mode, and migrates
nothing here. On a shared server that promotes the schema for every client of
the server, so upgrade them first. If the pull stops with a refusal instead,
first rule out what another pull fixes: a failed fetch (the refusal says so),
remote sync turned off by `dolt.local-only` (pull with
`BD_DOLT_LOCAL_ONLY=false bd dolt pull`, which leaves the setting as it is),
or a remote that a different bd release migrated (install that release). In
embedded mode a pull does not fetch an `origin` that is also a federation peer
with stored credentials, and the refusal says so: run
`bd federation status --peer origin` with the bd release the database was last
used with, which with bd 1.3 or later fetches it with the stored credentials,
then pull again. A clone with work of its own needs the steps below.

If both clones migrated independently, a pull can fail with
`cannot merge because table dependencies has different primary keys in its common ancestor`.
Stop syncing and follow [fork recovery](/recovery/init-safety#pk-fork-refused).

Before 1.5, for an **unmigrated embedded database** with all local work
already pushed, pull with the matching old binary and immediately switch to
the new release. If a
pull with an older release fails, [check for an uncommitted merge](/recovery/sync-failures#pull-fails-on-a-clone-still-on-the-old-release).

If you're unsure which binary matches, preserve the original workspace
and [bootstrap a fresh clone](/getting-started/sync-setup#cloning-to-a-new-computer). Bootstrap
leaves an existing database untouched. Compare the new clone with the
original export and recover any local-only work, including wisps, before
retiring the original.

## Restore a backup

Stop all clients and preserve the migrated database separately. Restore
the pre-upgrade backup **before** reinstalling the old binary.

- For a cold copy, put the saved `.beads/` back in place while nothing is using it.
- For an embedded or bd-managed database saved with `bd backup sync`,
  use 1.4.0 or 1.4.1 to run `bd backup restore --force <path>`. This
  overwrites the database. Confirm the destination and backup path first.
- Restore shared or external databases on the server.

A remote that already received the migration also holds the new schema.
Coordinate recovery across all clones before syncing again.

An older bd cannot open a proxied-server workspace whose Dolt root account has a password (one bd 1.4.1 created, one a 1.4.1-rc.2 binary opened, or one secured with `bd dolt secure-root`) until you remove it; follow *Going back to an older bd* in the [CHANGELOG](https://github.com/gastownhall/beads/blob/v1.4.1/CHANGELOG.md). bd 1.4.1 does not set a password on an existing workspace by itself.

## Pre-upgrade audit events on adopting clones

The audit log is local to each clone. On first open, Beads 1.4.0 and later
restore pre-upgrade events from local Dolt history.
If that history was squashed or the clone is shallow, check a full backup
from before the upgrade.

If bd reports `could not restore pre-upgrade audit events`, the audit
history is incomplete. Beads skips unreadable history and won't retry
automatically. Check a known issue with `bd history <id> --events` and
compare it with a readable clone or backup.

Keep a full copy before attempting repair. The
[audit recovery procedure](/getting-started/upgrading#pre-upgrade-audit-events-on-adopting-clones)
includes SQL for retrying a restore and for older releases. Have the
database operator try it on a disposable copy first. Resetting the marker
also reruns later clone-local migrations.
