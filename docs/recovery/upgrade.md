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
the pull on the server host. Forcing migration can strand the missing
commits ([#6368](https://github.com/gastownhall/beads/issues/6368)).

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

## Another clone already migrated

**Proxied workspace?** Stop. In 1.4.0, `bd bootstrap` can create a
separate embedded database while leaving the served database unchanged.
Only a managed local proxy with no unpushed work and a confirmed
fast-forward can use the [manual adoption procedure](https://github.com/gastownhall/beads/blob/v1.4.0/CHANGELOG.md#known-issues-1).

If both clones migrated independently, a pull can fail with
`cannot merge because table dependencies has different primary keys in its common ancestor`.
Stop syncing and follow [fork recovery](/recovery/init-safety#pk-fork-refused).

For an **unmigrated embedded database** with all local work already pushed,
pull with the matching old binary and immediately switch to 1.4.0. If a
pull with an older release fails, [check for an uncommitted merge](/recovery/sync-failures#pull-fails-on-a-clone-still-on-the-old-release).

If you're unsure which binary matches, preserve the original workspace
and [bootstrap a fresh clone](/getting-started/sync-setup). Bootstrap
leaves an existing database untouched. Compare the new clone with the
original export and recover any local-only work, including wisps, before
retiring the original.

## Restore a backup

Stop all clients and preserve the migrated database separately. Restore
the pre-upgrade backup **before** reinstalling the old binary.

- For a cold copy, put the saved `.beads/` back in place while nothing is using it.
- For an embedded or bd-managed database saved with `bd backup sync`,
  use 1.4.0 to run `bd backup restore --force <path>`. This overwrites the
  database. Confirm the destination and backup path first.
- Restore shared or external databases on the server.

A remote that already received the migration also holds the new schema.
Coordinate recovery across all clones before syncing again.

## Pre-upgrade audit events on adopting clones

Since 1.3.0 the `events` audit table (what `bd history "<id>" --events` shows)
is clone-local: migration 0062 commits the drop of the old versioned table,
and that drop replicates, but the clone-local table that replaces it does not.
Only the clone that ran the migration keeps its rows. Every clone that adopts
the migrated database instead starts with an **empty** `events` table
([#7039](https://github.com/gastownhall/beads/issues/7039)). That covers a
clone that takes a pull from the migrator, one re-cloned by `bd bootstrap`,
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
  pre-upgrade rows to read; bd completes silently. A full backup taken
  before the upgrade may still hold them.

If bd reports `could not restore pre-upgrade audit events`, the audit
history is incomplete. Beads skips unreadable history and won't retry
automatically. Check a known issue with `bd history <id> --events` and
compare it with a readable clone or backup.

Keep a full copy before attempting repair. The
[version-specific audit recovery procedure](https://github.com/gastownhall/beads/blob/v1.4.0/docs/getting-started/upgrading.md#pre-upgrade-audit-events-on-adopting-clones)
includes SQL for retrying a restore and for older releases. Have the
database operator try it on a disposable copy first. Resetting the marker
also reruns later clone-local migrations.
