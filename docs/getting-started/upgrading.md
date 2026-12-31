---
title: Upgrading
description: Upgrade the bd binary, refresh git hooks, run schema migrations, and handle remote-backed and cross-era databases
---

How to upgrade bd and keep your projects in sync.

<Warning>
**Beads 1.5 migrations are one-way.** Before installing, stop agents, `bd serve` and other writers. Unset `BD_ALLOW_MIGRATE` and `BD_ALLOW_REMOTE_MIGRATE` wherever `bd` runs. Either set to `1` can grant consent to the first command. [Back up with your current binary](#back-up-first-with-the-binary-you-have-now). Even reads and exports can fail until you migrate.

Running `bd migrate schema` grants consent without a prompt. Agents should stop at a refusal and show the operator the options. To go back, [restore the backup](#recovery-after-upgrade).
</Warning>

If you use Gas City, upgrade it to [Gas City 1.6.0](https://github.com/gastownhall/gascity/releases/tag/v1.6.0) or later first, then run the bd command it names for each scope. Earlier Gas City releases can't use a database bd 1.5 migrated.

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

For [shared or proxied servers](#shared-servers) or [older storage layouts](#cross-era-upgrades), follow the linked procedure instead. With a [shared remote](#remote-backed-databases-and-multiple-clones), upgrade the designated migrator first.

1. With your current `bd`, sync remote-backed databases before installing the
   new binary:
   `bd dolt pull`
   `bd dolt commit`
   `bd dolt push`
2. [Back up](#back-up-first-with-the-binary-you-have-now) **with that same current binary** outside `.beads/` on each machine.
3. Upgrade using the command that matches your install method.
4. Run `bd migrate schema` once per database, or the form bd's refusal names, such as `bd migrate schema --force` on a proxied-server workspace (see [Database Migrations](#database-migrations)). With a remote, only the designated migrator runs it, then publishes with `bd dolt push`.
5. [Verify the upgrade](#after-upgrading).

Other clones must not migrate independently. After the migrator pushes, each
other clone runs `bd dolt pull` with its current binary, then installs the new
one. A clone that already has the new binary runs `bd dolt pull` with it when
it has no unpushed commits and no uncommitted changes; otherwise follow
[upgrade recovery](/recovery/upgrade#another-clone-already-migrated).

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
| From source (Unix shell) | macOS, Linux, FreeBSD | [Build and install v1.5.1](#from-source) |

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
git fetch --tags
git switch --detach v1.5.1
make build
sudo mv bd /usr/local/bin/
```

## After Upgrading

**Important:** After migrating, update your hooks if you use Git:

```bash
# 1. Check what changed
bd info --whats-new

# 2. Update git hooks to match new version
bd hooks install

# 3. Check for any outdated hooks
bd info  # Shows warnings if hooks are outdated

# 4. Check ready work after migration
bd ready
```

The 1.5 migration recomputes the blocked flags; see [Repair blocked flags](#repair-blocked-flags-after-migrating). In server mode, run `bd migrate` once if `bd doctor` still reports an older bd's version marker.

**Why update hooks?** Git hooks are versioned with bd. Outdated hooks may miss export refresh, legacy fallback, or safety fixes.

## Database Migrations

Beads 1.5 moves schema v74 (1.4.x) to v75, and an older database (v66 from 1.3.x, or v53 from 1.2.2 and 1.1.x) through v74 to v75.

Coming from 1.4.0, a 1.4.1 release candidate or older, also stop each Dolt server an older bd started, once (`bd dolt stop`; the next command starts a proxied server again, and in server and shared-server mode run `bd dolt start`), so it restarts with its private `secure_file_priv` directory.

Check for pending migrations:

```bash
# Inspect migration plan (AI agents)
bd migrate --inspect --json

# Preview migration changes
bd migrate --dry-run
```

A proxied-server workspace refuses both (`proxy.migrate.unsupported`). There,
a read command such as `bd list` prints the pending migration in its refusal.

After backing up, the designated operator can consent with:

```bash
bd migrate schema
```

or with the form bd's refusal names, as *Upgrading to 1.5* below describes.

The migration can finish while the database opens. Even on the first run, you
may see `✓ Schema already at v75`. In proxied-server mode the command reports
`✓ Schema reconciled during provider open (proxied-server mode); schema now at v75`.

### Upgrading to 1.5

Every 1.4.x database has migration 0075 pending, followed by the clone-local
migration 0032. They change no table or column: together they recompute every
`is_blocked` flag (see [Repair blocked flags](#repair-blocked-flags-after-migrating)).
bd 1.5 applies them only with your consent, once per database. Bare
`bd migrate` does not consent. 1.5.1 adds no migration, so moving from 1.5.0
is a binary swap.

**Reads and writes before consent.** Until the database is migrated, bd 1.5
refuses writes. In embedded mode it refuses reads too, with
`This database is at schema v74; this bd release uses schema v75.` In server
and proxied-server mode a read command carries on while the database has every
column this bd reads, which a 1.4.x database does; in proxied-server mode each
read also prints the refusal as a warning. Coming from 1.3.x or older it does
not, and every read, export and backup fails with `schema version mismatch`
until you consent.

**The consent bd asks for.** Run the form the refusal names:

- **Embedded mode, or a server-mode database no other client shares:**
  `bd migrate schema`.
- **A shared server with no Dolt remote:** upgrade every client of the
  server first, then run `bd migrate schema` once, from one workspace already
  set up against it (`--global` for the shared global database). See
  [Shared servers](#shared-servers).
- **A database with a Dolt remote** (embedded or server mode): only the
  designated migrator consents. Run `bd migrate schema` there first, and
  follow any adopt, pull-first or forked-schema stop it prints instead of
  forcing. Where it names `--force` for the designated migrator, as on a
  shared server, run `bd migrate schema --force`. Then publish with
  `bd dolt push`. Every other clone takes the migrated database by pulling;
  see [Remote-backed databases](#remote-backed-databases-and-multiple-clones).
- **A proxied-server workspace** (Gas City's default) refuses the bare
  `bd migrate schema`. Stop every client of the workspace. If the database
  has a Dolt remote, run `bd list` first and follow any stop it prints
  instead of forcing. Then run `bd migrate schema --force` and restart the
  clients. A proxied-server workspace refuses `bd dolt push` and
  `bd dolt pull`, so those run where the database lives, on its server host.
- **A team or gateway server** has no client-side step: the server's operator
  migrates the database, and bd never does. bd 1.5 refuses a team server's v74
  database until then, so upgrade the clients together with the server.
- **A `bd connect` workspace** has no local database: consent on the host
  that runs `bd serve`, with the step for its setup above. A 1.5 `bd serve`
  refuses to start on a database with 0075 pending.

**One-way.** [Back up first](#back-up-first-with-the-binary-you-have-now),
with the bd you have now. After the migration, bd 1.4.x refuses the database
with `schema version mismatch: database is at v75, binary knows up to v74`, so
upgrade every bd that shares it together: each machine and clone, any
long-running `bd serve` (restart it) and Gas City.
`BD_IGNORE_SCHEMA_SKEW=1` (or `bd --ignore-schema-skew <command>`) lets a 1.4.x
bd open it anyway. 0075 changes no schema, so that is safe for this upgrade,
but treat it as a bridge until that bd is upgraded.

**Dolt 2.6.0 or newer**, as since 1.4.0. Outside embedded mode, bd refuses a
`dolt sql-server`, or a `dolt` binary on `PATH`, older than 2.6.0 (`bd doctor`
is exempt). Upgrade such a server and restart it before you migrate.

**What the migration looks like.** The recompute runs in the command that
applies 0075, right after it. On a terminal, a database that holds at least
one issue prints `Recomputing is_blocked for every issue and wisp` and then
`flipped N is_blocked flag(s)` on stderr. It checks every issue and wisp
against the dependency graph, so on a large database this one command takes
noticeably longer. bd commits `issues`, `dependencies` and `metadata` together
in one commit whose message starts `schema: repair is_blocked flags left by 0059`.
The recompute writes no mutation journal rows, so a consumer that reads
readiness only from the journal must refresh its snapshot. If the command is
interrupted, the next command that migrates the database finishes the
recompute without asking for consent again.

**Gas City:** bd 1.5 needs Gas City 1.6.0 or later, which links the beads 1.5
library and admits bd 1.5.x. Gas City 1.5.2 and 1.5.3 refuse bd 1.5, and
earlier Gas City releases can't use a database bd 1.5 migrated. Upgrade Gas City
first, then every bd that uses the city's stores, together. Gas City never
migrates an existing database: `gc start` names the bd command for each one.
Its own steps are in the Gas City
[1.6.0 upgrade notes](https://github.com/gastownhall/gascity/blob/v1.6.0/CHANGELOG.md#upgrading-notes).

#### Root password on proxied-server workspaces

bd 1.4.1 and later give a new proxied-server workspace a Dolt root password,
kept in `.beads/dolt/root_password` (mode 0600; do not commit it). An existing
workspace keeps its passwordless root until `bd dolt secure-root` opts it in:
bd never adds a password to an existing workspace by itself. bd binds that file
under a key kept for the HOME it runs with (`~/.beads/private/root-binding.key`
by default), so bd processes that open one workspace under different HOMEs,
such as an orchestrator's supervisor and its agents, re-bind it in turn.
bd 1.5.1 fixes a race in that re-binding: two re-binds at once could lose the
password, after which every bd command on the workspace failed with "the
server refuses root both with the password stored in root_password and with an
empty one". Only workspaces whose root has such a password are affected; a
passwordless root is not.

**Upgrade every bd that opens a shared store together, to 1.5.1.** bd 1.4.1
through 1.5.0, and programs built with those beads versions (Gas City 1.6.0
builds in beads 1.5.0 and opens stores in process), do not take 1.5.1's lock
and can still replace the password while a 1.5.1 bd uses the store. Until every
one of them is on 1.5.1, they must share one `root-binding.key`: run them under
the same HOME, or copy one participant's key to every place that holds a key,
as a copy owned by the same user (not a symlink) with mode 0600, in its
`private` directory, which must be mode 0700. bd refuses a symlinked key and
replaces a key with a looser mode by a new one, which undoes the copy.

Even on 1.5.1, run the first bd command on a new workspace (or `bd init`) under
one HOME before other HOMEs use it: two HOMEs that open a brand-new workspace at
once, before its server first starts, can still replace each other's password.
The [1.5.1 upgrade notes](https://github.com/gastownhall/beads/blob/v1.5.1/CHANGELOG.md#upgrade-notes)
say where each participant's key lives, and how to recover a workspace that is
already locked out.

### Upgrading from 1.4.x to 1.5

Beads 1.4.0, 1.4.1 and 1.4.2 all use schema v74, and 1.5 uses v75. Every 1.4.x
database therefore has one migration pending: 0075, followed by the
clone-local migration 0032. Neither adds or changes a table or column. 0075
records that the database owes a full recompute of its `is_blocked` flags (the
repair described in
[Repair blocked flags after migrating](#repair-blocked-flags-after-migrating)),
and 0032 runs it.

bd 1.5 does not apply the migration until you consent. Until then it refuses
the database. In embedded mode it refuses read commands too, and prints:

```
This database is at schema v74; this bd release uses schema v75.
bd no longer upgrades a database automatically (see the release notes).

  To upgrade this database (one-way; older bd releases cannot read it):
      bd migrate schema

  To keep the current schema, keep using the bd release that created it.

  Scripted/CI consent: BD_ALLOW_MIGRATE=1 bd <command>
```

[Back up with 1.4.x](#back-up-first-with-the-binary-you-have-now), install
1.5, then consent once per database with the step for your setup.

**Embedded (the default) or server mode:**

```bash
bd migrate schema
```

On a shared server, upgrade every client first, then run it once from one
workspace (add `--global` for the shared global database). A server-mode
database that also has a Dolt remote is migrated from exactly one machine:
run `bd migrate schema` there first, because in server mode a read command
such as `bd list` does not show the remote-migrate gate's stops. If it prints
an adopt, pull-first or forked-schema stop, follow that stop instead of
forcing. If it refuses and names `--force` for the designated migrator, as it
does on a shared server, run `bd migrate schema --force`. Then publish with
`bd dolt push` (see [Shared servers](#shared-servers)).

**Proxied-server workspace** (Gas City's default). bd 1.5 refuses the bare
command there with `migrate schema is not supported in proxied-server mode
without --force`: migrating "promotes the schema underneath every library
client connected to this proxy's backend, and the proxy does not track
them."

1. Stop every client of the workspace (for a Gas City city, `gc stop`).
2. If the database has a Dolt remote, run `bd list` first. If it prints a
   stop (adopt, pull first, or forked schema), follow it instead of forcing.
3. In the workspace (with a Dolt remote, on one clone of that remote only), run:

   ```bash
   bd migrate schema --force
   ```

4. Restart the clients (for a Gas City city, `gc start`).
5. If the database has a Dolt remote, publish with `bd dolt push` from a
   workspace with direct access to the database: the proxied workspace
   refuses it.

**Team server or gateway server.** The server owns the schema, and bd never
migrates it. The server's operator upgrades the database (`bts migrate` for a
team server); there is no client-side step. bd 1.5 refuses a team server's
v74 database until `bts migrate` runs, with no override, and bd 1.4.x refuses
it afterwards, so upgrade the clients together with the server.

**`bd connect` workspaces.** These reach a `bd serve` over HTTP and have no
local database. Consent happens in the workspace of the host that runs
`bd serve`, with the step for its setup above. A 1.5 `bd serve` refuses to
start on a database with 0075 pending.

Bare `bd migrate` is not consent: while 0075 is pending it is refused, and
the database stays at v74. `--force` on `bd migrate`
or `bd migrate schema` also consents. For scripts and CI, where nobody can
answer, `BD_ALLOW_MIGRATE=1` on a command consents without either.
`BD_ALLOW_REMOTE_MIGRATE=1` is accepted as an alias, and it is the one of the
two that the shared-server and remote-migrate gates accept. Like `--force`,
it skips the remote-migrate gate's stops (adopt, pull first, forked schema),
and in a proxied-server workspace it consents for any command, without the
reminder to stop the clients. Use it on one clone or job only; in a
proxied-server workspace use `bd migrate schema --force`.

#### Remote-backed databases

Consent on one clone only, the designated migrator, and publish with
`bd dolt push`. Before the migrator migrates, every other clone uses 1.4.x
to commit and push its local work, such as the commit `bd init --remote`
makes, and the migrator pulls it with 1.4.x, so each of those clones can later
fast-forward to the migrated database with `bd dolt pull`. Instead of
consenting, every other clone then takes the migrated database, as in
[Remote-backed databases and multiple clones](#remote-backed-databases-and-multiple-clones):
`bd dolt pull` with 1.4.x, then install 1.5 straight away. The pull brings
schema v75 and the repaired flags, so nothing is pending and that clone needs
no consent. On its first open under 1.5 it recomputes only its own wisps,
which never replicate. In a proxied-server workspace the push and pull run on
the server host. If the remote-migrate gate stops the designated migrator's
`bd migrate schema` instead, follow the options it prints.

If an embedded clone already runs 1.5 when the migrated database reaches the
remote, bd fast-forwards it to that database by itself when its last fetch
already saw it and nothing local would be lost, and directs you to adopt it
when something would be. If the clone's last fetch came before the
migrator's push, it still looks level with its remote: it prints the line
below and refuses with the consent message. Do not consent on that clone. Run
`bd dolt pull` there instead. In embedded and server mode alike, the 1.5 pull
fetches first and, when the clone has no unpushed commits and no uncommitted
changes, fast-forwards it to the migrated database. A clone with commits or
changes of its own stops with the adopt message, and the pull moves nothing.
A clone set up with `bd init --remote` is one, unless it pushed the `bd init`
commit that command makes before the migration: once the migrated database is
on the remote, 1.5 refuses that push and the 1.4.x push is rejected as a
non-fast-forward. On a clone that stops this way, run `bd dolt pull` with
1.4.x, then use 1.5 again. If that message names `bd bootstrap`, take the same
1.4.x pull: `bd bootstrap` does not replace an existing database.
Without a 1.4.x binary, follow
[upgrade recovery](/recovery/upgrade#another-clone-already-migrated).

On an embedded clone that is level with its remote, a command other than
`bd migrate schema` can print this line and then refuse with the consent
message above
([#8837](https://github.com/gastownhall/beads/issues/8837)). So can a write
on a server-mode clone whose server bd started for that workspace alone.
Shared and proxied stores never print it:

```
Smart gate (BD_SMART_GATE): auto-applying 1 pending deterministic schema migration to a remote-backed database (v74, remote at same version — safe first-mover, concurrent migrators converge; #4516). Run `bd dolt push` after.
```

Nothing was applied, despite the first line. On the designated migrator, run
`bd migrate schema`, then `bd dolt push`.

#### The is_blocked recompute

The recompute runs in the command that applies 0075, right after it. On a
terminal, `bd migrate schema` prints a progress line for each migration,
`Applying migration 0075: repair_is_blocked_after_0059…` and then the same
line for 0032, and ends with `✓ Schema already at v75`. On a database that
holds at least one issue, it prints
`Recomputing is_blocked for every issue and wisp` between the two progress
lines, followed by `flipped N is_blocked flag(s)`. On a database with no
issues, those lines do not appear: bd recomputes only this clone's wisps, and
prints a line only if it changes a flag.

The recompute checks every issue and wisp against the dependency graph, so on
a large database this one command takes noticeably longer than the ones after
it. Rows keep their `updated_at`. bd commits `issues`, `dependencies` and
`metadata` together in one commit whose message starts
`schema: repair is_blocked flags left by 0059`. The recompute writes no
mutation journal rows, so a consumer that reads readiness only from the
journal must refresh its snapshot. If the command is interrupted, the next
command that migrates the database (in embedded mode, any command) finishes
the recompute without asking for consent again. (Interrupted before 0075 was
recorded, the database still needs consent.)

#### Upgrade every bd that shares the database

After the migration, bd 1.4.x refuses the database:

```
schema version mismatch: database is at v75, binary knows up to v74 (1 migration ahead)
```

So every bd that opens a shared database moves to 1.5 together: each machine
and clone, any long-running `bd serve`, and Gas City. The override
`BD_IGNORE_SCHEMA_SKEW=1` (or `bd --ignore-schema-skew <command>`) lets a
1.4.x bd open it anyway. For this release that is safe, because 0075 changes
no schema, but treat it as a bridge until that bd is upgraded.

**Gas City.** Upgrade Gas City to 1.6.0 first, then run the bd command it
names for each scope.

### Upgrading to 1.3.0

A 1.2.2 or 1.1.x database sits at schema v53, and 1.3.0 knows v66. That is more
than a routine upgrade: 1.2.2 was a recovery release that shipped the 1.1 code
under a higher version number, so there is a release line's worth of schema
between the two.

#### Back up first, with the binary you have now

For 1.5, sync first, then copy the whole `.beads/` directory while no process is using it. Use a fresh location outside the project, for example `cp -R .beads ../beads-before-1.5` in a Unix shell. Back up shared or external Dolt databases on the server with `dolt backup`.

The automatic backup under `.beads/backup/` can be overwritten after migration. A JSONL export omits history and audit events. For a remote-backed store, **also** export local-only work such as wisps on each clone with `bd export --all -o ../pre-migrate.jsonl`. Use a different destination for each clone. Do this before installing 1.5.

For a Dolt-native snapshot that keeps history and config, configure a
destination and sync it. Bare `bd backup` takes no backup — it is a command
group that prints help and exits 0:

```bash
bd backup init ../beads-backup          # once, to configure a destination
bd backup sync                         # take the snapshot
```

#### What the migration looks like

On an embedded or local store, the first command you run after installing
1.3.0 applies the whole set, in place. (A shared `dolt sql-server` is never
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
likely affected too. Beads 1.5's migration repairs them: migration 0075 and
the clone-local migration 0032 that follows it recompute every flag. Before
1.5, upgrading bd did not fix these rows, because 0059 never runs again.

**On Beads 1.4.0 through 1.4.2, as on v1.3.4 or earlier, repair the flags by hand.**
Run `bd recompute-blocked --json` once in each
database, and in each clone with wisps. It recomputes every flag from the
dependency graph and commits the result, so it is safe on any database and
changes nothing where the flags already agree. It works in embedded, server
and proxied-server mode, so run it even where `bd doctor` cannot check blocked
state. Its `"rows_corrected"` counts flags it changed,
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

Upgrade all clients before resuming work. After a 1.5 migration, bd 1.4.x
refuses the database. bd 1.3.x can still write to a migrated database through
a proxied-server workspace, except one with a server root of its own whose Dolt
root account has a password: a workspace bd 1.4.1 or later created, one a
1.4.1-rc.2 binary opened, or one secured with `bd dolt secure-root`. There
every older bd (1.4.1-rc.1, 1.4.0, 1.3.x and earlier) fails with
`Error 1045 (28000)`, and bd 1.3.x first with `timeout waiting for proxy` while
a proxy from bd 1.4 or later runs. bd 1.4.1 and later leave an existing
workspace's passwordless root as it is; secure it with `bd dolt secure-root`
once every client is 1.4.1 or later (with bd 1.5, Gas City 1.6.0 or later), and
keep every bd that opens it on one key until all of them are on 1.5.1 (see
[Root password on proxied-server workspaces](#root-password-on-proxied-server-workspaces)).
Check for a second binary earlier in your `PATH` with `which -a bd`, and
restart any long-running `bd serve` — noting that `bd --readonly serve` is now
refused outright, so a server scripted with that flag will not come back up
until you drop it.

If the store is a shared `dolt sql-server` rather than a local one, follow
[Shared servers](#shared-servers) below: bd will not migrate it without
explicit consent, precisely so the fleet upgrade can come first.

To go back after a 1.5 migration, [restore your pre-upgrade backup](#recovery-after-upgrade).

If `bd upgrade review` reports no previous version after a 1.3.x upgrade,
run `bd info --whats-new` after migration.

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

- **requires consent** even when the remote is at the same schema version.
  Only the designated clone should run `bd migrate schema` and publish the result.
- **stops and directs you to adopt** when the remote has already been
  migrated by another clone. From bd 1.5 the adopt is `bd dolt pull`: it
  fetches the remote and, when this clone has no unpushed commits and no
  uncommitted changes, fast-forwards it to the migrated database without
  migrating anything here. A clone with commits or changes of its own still
  stops; see *Multiple clones sharing one remote* below. Releases before 1.5
  name `bd bootstrap` here, which reports `Nothing to do.` on a clone that
  already has a local database.
- **stops for a human decision** when this clone and the remote applied
  different content for the same migration (a genuine fork), or when the
  remote's schema state cannot be read from the cached ref.

Set `BD_SMART_GATE=0` to opt out and make the gate block unconditionally.
The recipes below are the explicit path and work the same in either mode.

**Important ordering:** once the new binary is installed, a database with
pending migrations is gated on **every** open — `bd dolt push` is refused
too, not just `bd migrate`. So do all syncing with your **current** binary,
*before* you install the new one.

`bd dolt pull` gets through in two cases, and the gate names each one when it
applies:

- The *data-behind* stop: this clone is level with the remote on schema but
  is missing commits it has not pulled. The pull is the remedy, because
  migrating before it is what wedges the clone. See
  [Clone behind the remote](#clone-behind-the-remote).
- From bd 1.5, *adopting*: another clone has migrated and pushed, and this
  clone has no unpushed commits and no uncommitted changes. The pull fetches
  first and fast-forwards this clone to the migrated database; nothing is
  migrated here. On a shared server that promotes the schema for every client
  of the server, so upgrade them first.

Every other pending-migration refusal still stops the pull, and the pull then
moves nothing: a clone with commits or changes of its own (they would have to
merge into the migrated history), a forked schema, and a remote that no clone
has migrated yet. With `dolt.local-only` set, the pull does not contact the
remote at all. A proxied-server workspace refuses `bd dolt pull` outright, so
there the pull runs on the server host instead. The ordering rule above is
still what to plan for.

**Back up before you migrate.** Schema migrations assume the database matches
the shape the previous migrations left behind; real databases sometimes drift
(interrupted writes, tooling bugs, very old bootstraps). [Back up outside the workspace](#back-up-first-with-the-binary-you-have-now) and export local-only issues on each clone.

`bd export` captures issues, not Dolt history or config — for a full snapshot
also copy the `.beads` directory (or `dolt backup` in server mode) while no
`bd` command is running.

**Single clone (including a solo user with a remote):**

```bash
bd dolt pull
bd dolt commit
bd dolt push                              # 1. CURRENT binary: publish all local work
bd export --all -o ../pre-migrate.jsonl   # 2. in addition to the database backup
```

Install the new binary (step 3), then run:

```bash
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
bd export --all -o ../pre-migrate.jsonl
```

Take a full backup on each machine. Stop if any step fails. The next commands run on different machines.

```bash
# 2. Designated migrator ONLY, once every other clone has finished step 1:
#    run step 1's pull, commit and push once more with the CURRENT binary,
#    then install the new binary, migrate and publish.
bd migrate schema
bd dolt push
```

```bash
# 3. Every OTHER clone, after the migrator has pushed: pull the migrated
#    database while still on the CURRENT binary, then install the new binary.
bd dolt pull
bd version                    # after installing: confirm the new version
```

The pull in step 3 brings the migrated schema down with the data, so the new
binary finds nothing to migrate and the clone keeps its local state. After
that pull, install straight away without running other old commands. On the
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

**A clone that already runs the new binary** can still take step 3 from bd
1.5 on: run `bd dolt pull` with the new binary. If the clone finished step 1
(no unpushed commits, no uncommitted changes), the pull fetches the
migrator's push and fast-forwards to the migrated database, in embedded and
server mode alike, and the new binary then finds nothing to migrate. On a
shared server that promotes the schema for every client of the server, so
upgrade them first.

If the pull stops with a refusal instead, check why before re-cloning. Under
`dolt.local-only` a plain pull fetches nothing: run
`BD_DOLT_LOCAL_ONLY=false bd dolt pull`, which syncs that one pull and leaves
the setting as it is. When the fetch fails, the refusal says so; fix that and
pull again. In embedded mode the pull does not fetch an `origin` that is also
a federation peer with stored credentials, and pulling again will not fetch it
either; the refusal says so. With the bd release the database was last used
with, run `bd federation status --peer origin`, which with bd 1.3 or later
fetches it with the stored credentials, then pull again with the new binary.
The pull also cannot fast-forward
to a remote that a different bd release migrated; install the migrator's
release and pull again. Otherwise the clone has work of its own. As the
refusal says, save a copy with the bd release the clone was upgraded from, then
run `bd dolt pull` with that release, which merges the migrated database with
the clone's own work; bd 1.5 then opens the result. In proxied-server mode that
pull runs on the server host, and under `dolt.local-only` with
`BD_DOLT_LOCAL_ONLY=false`. Re-cloning, below, is the other way. Releases before
1.5 do not fetch before the gate decides, so there a clone that already runs
the new binary usually needs the same recipe. `bd bootstrap` never replaces
an existing database — run against one, it prints `Database already exists`
and `Nothing to do.` and leaves the clone on the old schema — so in embedded
mode move the local database aside first, then re-apply the step 1 backup:

```bash
mv .beads/embeddeddolt ../embeddeddolt.pre-adopt   # embedded mode (the default)
bd bootstrap                                 # clones the migrated database from the remote
bd import ../pre-migrate.jsonl    # restores what a re-clone cannot bring
```

The re-clone brings only what the remote has, so the import restores this
clone's clone-local beads (wisps, for example) and anything step 1 did not
push; rows the remote already holds in a newer version are skipped as stale.
The backup has to come from the old binary, as in step 1: on a clone with
pending migrations the new binary's `bd export` fails. Keep the moved-aside
directory until you have checked the result. For a server or proxy,
[check the recovery procedure](/recovery/upgrade#another-clone-already-migrated)
before moving anything. In a proxied workspace `bd bootstrap` can create a separate embedded database.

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
As of 1.5.1, full diagnostics require server mode.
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
designated migrator can consent with `bd migrate schema`.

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

Do **not** force past this stop. `bd migrate schema --force` (or
`bd migrate --force`) applies the migration while the clone is still behind —
precisely the state the stop exists to prevent — and the `bd dolt push` that
would follow is rejected as a non-fast-forward anyway.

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
`bd migrate` verb (since 1.5, also the bare `bd migrate schema`) but not
`bd migrate schema --force`, and
`BD_ALLOW_REMOTE_MIGRATE=1` grants the same consent to any command. Both are
honored before this stop is reached, so the stop never sees them: run either
one before the pull and it migrates the database while it is still behind.
Do not reach for either to get past the stop.

### Shared servers

A server-mode database is served to every `bd` client connected to that
`dolt sql-server`, so a schema migration is not a local event: it promotes the
schema version for **all** of them at once. Even if older clients still
connect, they must stay stopped until upgraded. Back up each database before
upgrading the Dolt CLI and SQL servers to 2.6.0 or newer. Restart managed
servers with `bd dolt stop` then `bd dolt start`. For a proxy, use only
`bd dolt stop`. The next command starts the proxy.

Upgrade one server's clients like this:

```bash
# 0. Back up each database on the server before installing either upgrade.
# 1. Upgrade bd on every client of the server. Until step 2 an upgraded
#    client cannot write, and coming from bd 1.3.x or older it cannot read
#    issues either (see below): do steps 1-3 in one sitting.
bd version                     # on each client, confirm the new version

# 2. Once, from a workspace already set up against this server: consent.
bd migrate schema              # add --global for the shared global database

# 3. Confirm.
bd doctor
```

A 1.3.1 client could still read some 1.2.x servers ([#7285](https://github.com/gastownhall/beads/issues/7285)).
Between steps 1 and 2, an upgraded client's writes are refused with the gate's
guidance. Its reads keep working only while the old schema has every column
the new `bd` reads. Coming from 1.4.x to 1.5 they do: 0075 adds no column.
Coming from bd 1.3.x or older to 1.4 or later, every issue read fails with
`schema version mismatch` until step 2: 1.4 and later read `arrival_seq`
(migration 0073), which the old schema lacks, and `BD_IGNORE_SCHEMA_SKEW=1`
does not help. Back up with the old `bd` first, since `bd export` and
`bd backup` are refused too. Nothing is silently promoted, so there is no
deadline, but plan steps 1-3 as one sitting.

That includes a server still at v53 or older (1.1.x, or 1.2.2, the
re-release of the 1.1 line): 1.4 and later refuse its reads at open with the
same `schema version mismatch` (bd 1.3 failed them later, with
`table not found: leases`;
[#6929](https://github.com/gastownhall/beads/issues/6929)).

**If the shared server also has a Dolt remote**, step 2 is not enough. Two
hazards now apply at once — the co-resident lockout above and the cross-clone
fork of [Remote-backed databases](#remote-backed-databases-and-multiple-clones)
— so `bd` requires the stronger designated-migrator consent it describes:
`bd migrate schema --force`, from exactly one machine, followed by
`bd dolt push`. If another clone has already migrated and pushed, adopt its
database instead of migrating, as described under
[Remote-backed databases](#remote-backed-databases-and-multiple-clones) —
`bd bootstrap` alone does not replace an existing database. On a shared
server, adopting also promotes the schema for every client of that server, so
step 1 still comes first either way.

In proxied-server mode, which refuses `bd migrate` and `bd dolt push`, the
designated migrator stops every library client connected to the proxy's
backend, runs the same `bd migrate schema --force`, restarts the clients, and
pushes from the server host. That `--force` skips the adopt and pull-first
stops, so run a read command such as `bd list` first: if it prints one of
those stops, follow it instead of forcing.

<Warning>
Migrating is one-way for the fleet: after a 1.5 migration, bd 1.4.x refuses
the database. A 1.3.4 proxied client can still read and write a migrated
database, except in a proxied-server workspace with a server root of its own
whose Dolt root account has a password (one bd 1.4.1 or later created, one a
1.4.1-rc.2 binary opened, or one secured with `bd dolt secure-root`): there
every older bd (1.4.1-rc.1, 1.4.0, 1.3.x and earlier) fails with
`Error 1045 (28000)`, and bd 1.3.x first with `timeout waiting for proxy` while
a proxy from bd 1.4 or later runs. Stop all clients first and verify step 1.
</Warning>

A new client **joining** a server whose schema is behind is refused before its
workspace is written, so there is nothing to run `bd migrate schema` from
there. Do step 2 from a client that is already set up.

The same rules apply in **proxied-server mode**, which is a shared server
reached through a local proxy. Four differences worth knowing:

- step 2 is `bd migrate schema --force`. Since 1.5 the bare
  `bd migrate schema` is refused there (`proxy.migrate.unsupported`; 1.4.x
  does not refuse it), and `BD_ALLOW_REMOTE_MIGRATE=1` does
  not get past that refusal: in this mode opening the store applies the
  migration, which changes the schema underneath every library client
  connected to the proxy's backend, and the proxy does not track those
  clients. Stop them, run the forced command (it prints a reminder to stderr),
  then restart them. With a Dolt remote, that `--force` is also the
  designated-migrator consent described above. Because the bare command is
  refused, it is not a CI check here;
- read commands print the refusal as a warning and keep serving the current
  schema only while it has every column this `bd` reads. Coming from 1.4.x to
  1.5 it does. Coming from bd 1.3.x or older it does not, and they fail with
  `schema version mismatch` until step 2, as in server mode;
- `bd serve` refuses to start against a database with pending migrations,
  because a daemon has no operator to consent for it. Reconcile the schema
  first with step 2, then start the daemon.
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
| `.beads/dolt/` holding anything, with missing metadata or persisted `dolt_mode` blank/`embedded`, a witness whose major version is 1 or newer, and no server selection | Refused since 1.5, unless `.beads/embeddeddolt/` already exists; 1.4.x may open an empty embedded database: see [Current-era Dolt root without a server selection](#current-era-dolt-root-without-a-server-selection) |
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
`.beads/embeddeddolt/` beside the root and report no issues. Beads 1.4.x can
do this. Beads 1.5 refuses such a workspace instead, with
`Dolt data root .beads/dolt without a server selection`, and changes nothing,
unless `.beads/embeddeddolt/` already exists, which it opens as before. Stop
writes and preserve both directories.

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

**If an embedded database already exists.** Beads may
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

[Back up first](#back-up-first-with-the-binary-you-have-now). Only the designated migrator should run `bd migrate schema`.

```bash
bd migrate --dry-run
bd migrate schema
```

### Recovery after upgrade

[Restore the pre-upgrade backup](/recovery/upgrade#restore-a-backup) before reinstalling the old binary. Stop all clients and preserve the migrated database separately. For a backup made with `bd backup sync` on an embedded or bd-managed database, verify the path and destination before overwriting the database with the bd you upgraded to:

```bash
bd backup restore --force ../beads-backup
```

A bd older than 1.4.1 cannot open a proxied-server workspace whose Dolt root account has a password (one bd 1.4.1 or later created, one a 1.4.1-rc.2 binary opened, or one secured with `bd dolt secure-root`) until you remove it; follow *Going back to an older bd* in the [CHANGELOG](https://github.com/gastownhall/beads/blob/v1.4.1/CHANGELOG.md). bd 1.4.1 and later do not set a password on an existing workspace by themselves.

A Dolt remote may already contain the migrated schema. Coordinate recovery across clones before syncing.
