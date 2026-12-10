---
title: History Bloat
description: Shed reachable Dolt history that dolt gc cannot reclaim
---

Every bead write mints a Dolt commit, and Dolt keeps every byte a reachable
commit references — `dolt gc` only reclaims what nothing points to. A
workspace that has accumulated months of high-frequency writes can grow far
past its live data (gigabytes of storage for a few thousand beads) while
`dolt gc` reclaims nothing, because the entire chain is still reachable from
your branch. This runbook squashes that chain to a single baseline commit so
the old history becomes collectable, without touching your live data.

<Warning>
This procedure rewrites history. Every other clone of the database becomes
unmergeable and must re-clone, and remotes and backups must be re-pointed.
Run it in a fenced window: all writers stopped **on every machine that syncs
this database**, backup verified first. Current bd refuses to pull or push
from a clone still holding the old history, but a machine running an older
bd syncs it straight back, so the fence stays mandatory.
</Warning>

## Symptoms

- The Dolt data directory (or its remote/backup) is large and growing while
  `bd stats` shows a modest number of beads
- `dolt gc` and `dolt gc --full` reclaim little or nothing
- Cloning or pulling the database is slow far out of proportion to its content

## Diagnosis

Run these inside the Dolt data directory — `.beads/embeddeddolt/<database>/`
in embedded mode, `.beads/dolt/<database>/` in server mode:

```bash
# How big is the store?
du -sh .

# How deep is the history? Thousands of commits with a small live
# dataset means the history, not the data, is the bloat.
dolt log --oneline | wc -l

# Confirm gc has nothing unreachable to collect
dolt gc --full
```

If `dolt gc --full` frees the space, you are done — no squash needed.

## Solution

**Step 1:** Fence and back up. Stop every writer: agents, background
services, and — easiest to miss — any scheduled sync job (cron, launchd,
systemd) that pushes or pulls this database, on *every machine that syncs
it*, not just the one you squash on. List the machines and their sync units
by name and verify each is stopped. On a machine running a bd older than the
unrelated-history check (see Step 5), one live peer sync undoes the squash on
its next tick: it pulls the new baseline, cross-merges it into its old
chain, and pushes the entire old history back to the fresh remote. A
current bd refuses that pull, so its sync job fails on every tick instead
until the machine re-clones. In
server mode also stop the server after backing up. The backup is dolt-native
and keeps the full history, so it remains your rollback.

```bash
bd backup sync
bd dolt stop
```

**Step 2:** Squash to a single baseline. From the Dolt data directory,
re-commit the current tree directly on top of the root commit. Keeping the
root as the sole ancestor preserves a valid chain — do not try to "simplify"
further by starting an orphan branch:

```bash
root=$(dolt log --oneline | tail -1 | cut -d' ' -f1)
dolt reset --soft "$root"
dolt add -A
dolt commit -m "history squash: baseline $(date +%F)"
```

**Step 3:** Drop the other refs and collect. Anything still pointing at the
old chain keeps it alive — stale local branches and tags, and also the
*remote-tracking refs* left behind by every past push and fetch, which any
long-lived synced workspace has. Delete them all before collecting; Step 4's
force-push recreates the remote-tracking refs on the new chain:

```bash
dolt branch          # delete stale branches:       dolt branch -D <name>
dolt branch -r       # delete remote-tracking refs: dolt branch -rd <remote>/<branch>
dolt tag             # delete stale tags:           dolt tag -d <name>
dolt gc --full
du -sh .             # verify: the store should now be a fraction of its old size
```

If the size barely moved, a ref still anchors the old chain — re-check
`dolt branch`, `dolt branch -r`, and `dolt tag` for survivors and collect
again. (A failed collection does not endanger Step 4 — the push sends only
what the new baseline references — but this machine keeps the bloat until
the gc succeeds.)

**Step 4:** Re-point remotes and backups. The new history is unrelated to
the old, so the first publish must replace it:

```bash
bd dolt push --force
bd backup remove && bd backup init <path>   # fresh destination, then:
bd backup sync
```

<Warning>
A Dolt remote accumulates chunks monotonically: the force-push re-points the
remote's refs at the squashed chain but deletes nothing, so the *remote's*
storage does not shrink. To reclaim the published side too, rebuild the
remote's data plane from the squashed HEAD with `bd dolt remote reset-data`
(below), or replace the remote with a fresh path/prefix:
`bd dolt remote remove <name>`, `bd dolt remote add <name> <fresh-url>`,
then `bd dolt push --force`. Every other clone must re-clone after a squash
regardless, so replacing the remote costs nothing extra.
</Warning>

`bd dolt remote reset-data` replaces a remote's data plane in place with a
fresh store holding only live chunks. In server mode, restart the Dolt
server right before it (`bd dolt stop`, then `bd dolt start`; restart a
server bd does not run yourself), and do not push or pull that remote in
between:

```bash
bd dolt remote reset-data <name> --yes
```

That is how to shrink a *git-backed* remote (issue data riding your code
remote under `refs/dolt/data`), where there is no fresh path to pick — the
storage is the git repository itself, and its manifest lists every
historical table file as current, so the full old store stays reachable
even after the force-push. reset-data replaces the remote's Dolt data refs
with the fresh store; code branches are untouched. On a native `file://`
remote it clears the store directory and pushes again. It refuses a cloud
or hosted remote (`aws://`, `gs://`, `dolthub://`, ...): replace that one as
above.

<Warning>
A `file://` remote whose URL does not end in `.git` (`bd dolt remote list`
shows `file://`, not `git+file://`) and whose directory is a git repository, a
checkout or a bare repository, is not a native file store: Dolt keeps its
files among the repository's own. Do not run reset-data on such a remote; replace it with a
fresh URL as above. Releases up to and including v1.3.2 clear such a
checkout, `.git` and every working file included, and report a reset that
leaves a bare repository's old table files in place; later releases refuse
both.
</Warning>

The restart matters: a running sql-server keeps its view of every git
remote it has used, the force-push above included. Releases up to and
including v1.3.4 delete the remote's Dolt data refs and then force-push.
Once the refs are deleted under that view, the push through the server
hangs until a read timeout or reports success having written nothing, and
the remote is left without its Dolt data; running reset-data again right
after a restart rebuilds it. Deleting the refs by hand
(`git push origin :refs/dolt/data`) and force-pushing runs into the same
trap, so use reset-data.

Through a server, bd v1.4.0 and later never delete the data refs first:
reset-data pushes the fresh store to a temporary ref and then moves the
data ref to it, so the remote keeps its data until the new store is
complete, and the restart before it does no harm. The move leaves the
server's view of the remote stale instead: until the server restarts, it
takes the pre-reset store's table files for present on the remote, so a
push through it can write a manifest naming files the remote no longer
holds, or report a branch as up to date that the remote lacks. So those
releases restart bd's own server after the move, on the same port (in
shared-server mode, the shared server). Like `bd dolt stop`, that restart
commits any uncommitted changes in every database the server serves and
briefly interrupts them, which for the shared server includes other
workspaces' databases. They do not restart any other server, nor bd's own
while auto-start is off (`dolt.auto-start: false`,
`BEADS_DOLT_AUTO_START=0`) or, outside shared-server mode, while
`BEADS_DOLT_SERVER_MODE=1` or `dolt_server_port` declares it externally
managed. reset-data then exits non-zero once the reset is done, naming the
setting for bd's own server, and `--json` sets `server_restart_required`:
restart that server after reset-data returns, before the next push or pull
of that remote, and do not run reset-data again.

**Step 5:** Verify, then re-clone everywhere else. On this machine:

```bash
bd doctor
bd list -n 5
```

Every other clone of this database must be re-created from the squashed
remote. The two chains still share the root, so to Dolt an old clone's pull
is a clean cross-merge that re-anchors the entire old history, and a later
push resurrects the bloat on the squashed remote. bd refuses both: a pull
whose only shared commit with the remote predates the beads schema stops
before merging, and a plain push carrying such a merge (made by an older
bd) stops before pushing. The push fetches the remote's branch first and
checks what it would publish against that, so it also stops the clone that
pushed such a merge once the squash has been force-pushed over it again.
When that fetch fails, the push is checked against the clone's whole
history; a refusal then names the failure, since the remote may already hold
the merge, and offers no force push unless the remote has no such branch.
Such a refusal gives no steps to re-create the clone either: push again once
the remote can be fetched, and if bd refuses the push again, that refusal
gives them.
The clone is left unchanged, `bd sync` exits 1, and the message says where
each history starts. `bd dolt push --force` is not checked, and clones running an older
bd get no such check.

To re-create a clone that holds beads the remote lacks (written after its
last sync), carry them over: save its beads, replace its database with a
fresh clone of the squashed remote, and import the beads back. `bd bootstrap`
alone keeps a database that already exists, so the old one goes first, and
how depends on where it lives. `bd bootstrap` clones the remote that
`sync.remote` names (git origin's Dolt data when it is unset), so when the
refusal came from another remote, point `sync.remote` at that remote first.

In embedded mode, the default, the database is `.beads/embeddeddolt`:

```bash
bd export --all -o stale-clone.jsonl   # every bead this clone holds
bd config set sync.remote <url>        # only when sync.remote names another remote
mv .beads/embeddeddolt .beads/embeddeddolt.stale
bd bootstrap                           # re-clone the squashed remote
bd import --dry-run --json stale-clone.jsonl   # what the import would replace
bd import stale-clone.jsonl            # bring the clone's beads back
```

In server mode with the server bd runs for this workspace, the database is
under `.beads/dolt` (or `dolt_data_dir`). Stop the server first: a running
server keeps the moved database open, and `bd bootstrap` then fails with
`database exists` (Error 1007):

```bash
bd export --all -o stale-clone.jsonl
bd dolt stop
mv .beads/dolt .beads/dolt.stale
bd bootstrap
bd import --dry-run --json stale-clone.jsonl
bd import stale-clone.jsonl
```

A database on bd's shared server, or on a server bd does not run (one named
by `dolt_server_port`, `BEADS_DOLT_SERVER_MODE=1` or another host), lives in
that server's data directory, not under `.beads`, so moving a directory here
replaces nothing. Replace that one database on the server; its other
databases are left alone. Every clone that uses the database shares it, so
do this once, while none of them writes:

```bash
bd export --all -o stale-clone.jsonl
bd backup init <path>                  # unless a backup destination is set up
bd backup sync                         # a full copy of the old database
bd sql 'DROP DATABASE `<database>`'    # this clone's database: dolt_database in .beads/metadata.json
bd dolt stop                           # bd's shared server; restart any other server yourself
bd dolt start                          # bd's shared server only: it does not start on its own
bd bootstrap                           # clone the squashed remote into a new <database>
bd import --dry-run --json stale-clone.jsonl
bd import stale-clone.jsonl
```

The server writes the backup, so `<path>` is a path on its machine. Restart
the server before `bd bootstrap`: until it restarts, it can fail a clone of a
git-backed remote into the dropped database's name (`not a git repository`
under that database's `git-remote-cache`). bd never starts its shared server
on demand, so start it again with `bd dolt start`; until then, every
workspace on the shared server fails to reach it.

The refusal prints the steps for the clone at hand and the way it stores its
database, and lists the beads that are only in the clone and the ones that
differ from the remote. For a bead both hold, `bd import` replaces the
remote's copy with the clone's, as a whole, only when the clone's copy was
updated later (a later `updated_at`):
the remote's edits to that bead are then lost, and otherwise the clone's are.
The dry run lists the beads the import would replace under `updated_issues`;
to keep the remote's copy of one, delete its line from `stale-clone.jsonl`
before the import. Beads deleted on the remote since the clone last synced
come back with the import: close or delete them again.

If a refusal names a merge commit already on the remote (an older bd pushed
the old history back), it also says which of the two histories the clone
holds. Never push from a clone that holds the old history, not even with
`--force`: that puts the old history back. Re-create it, carrying its beads
over (above), once step 2 has published the squash again; export its beads
then, not before, so the beads it wrote while waiting come along. Keep the
squash from one clone that holds only the squashed history: the clone that
ran the squash, or one re-created from it.

1. Check what a force push would drop. The refusal lists the beads the
   remote holds beyond that clone, including any that other clones pushed
   on top of the merge. Re-create the ones you need in that clone, or make
   sure the clones that wrote them still hold them: they carry them over
   when they are re-created (above).
2. `bd dolt push --force` from that clone.
3. Re-create every other clone, the one that made the merge first.
4. Last, once nothing is missing, `bd dolt remote reset-data <name> --yes`.
   It rebuilds the remote from that clone's HEAD, so pull there first if
   another clone has pushed since step 2. What step 2 dropped is then gone
   for good.

Treat sync jobs and writers as separate switches. Re-enable each machine's
sync job only after *that machine* has re-cloned — verified, not assumed —
and unfence writers last; unfencing writers must never implicitly restart a
peer's sync job. One peer syncing from its old clone re-uploads the entire
pre-squash store to the fresh remote.

The first push from a re-cloned machine can be far larger than a routine
sync. If that machine's scheduled sync job enforces a timeout, the capped
push can die mid-upload on every tick, orphaning partial uploads on the
remote — run one manual `bd dolt push` (no timeout) right after re-cloning
and hand back to the schedule once it completes.

## Prevention

High-frequency coordination state lives in unversioned tables precisely so
routine agent traffic does not mint history — claim leases and
[wisps](/workflows/wisps) —
so bloat at this scale usually means something is writing versioned tables
in a tight loop. Find and fix that writer, watch data-directory growth over time, and
run `dolt gc` periodically so unreachable garbage never accumulates on top
of reachable history — with an occasional `dolt gc --full`, since a default
pass is generational and never revisits data an earlier pass moved to the old
generation.
