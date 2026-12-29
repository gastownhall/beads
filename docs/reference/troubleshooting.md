---
title: Troubleshooting
description: Fixes for common bd problems across installation, the database and Dolt server, sync, git hooks, dependencies, and platform-specific issues.
---

Common issues and solutions. For step-by-step runbooks, see the
[Recovery section](/recovery/index).

## Installation Issues

### `bd: command not found`

```bash
# Check if installed
which bd
go list -f {{.Target}} github.com/steveyegge/beads/cmd/bd

# Add Go bin to PATH (add to ~/.bashrc or ~/.zshrc)
export PATH="$PATH:$(go env GOPATH)/bin"

# Or reinstall with the recommended installer
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

### Wrong version of bd running

If `bd version` shows an unexpected version (e.g., older than what you just
installed), you likely have multiple `bd` binaries in your PATH:

```bash
# Check all bd binaries in PATH
which -a bd

# Example output showing conflict:
# /Users/you/go/bin/bd        <- From go install (older)
# /opt/homebrew/bin/bd        <- From Homebrew (newer)

# Verify after putting the intended installation first on PATH
which bd
bd version
```

This happens when a binary from an earlier `go install` sits in `~/go/bin/`
ahead of a newer package-manager install. Choose one installation method
(Homebrew recommended) and stick with it.

Git hooks can select a different `bd` than your interactive shell does; see
[Hooks run a different bd than your shell](#hooks-run-a-different-bd-than-your-shell).

### `zsh: killed bd` on macOS

Verify the download against the release checksums. If a fresh
[installation](/getting-started/installation) still crashes, please
[file an issue](https://github.com/gastownhall/beads/issues).

### Permission denied

```bash
chmod u+x "$(command -v bd)"

# Or install to a user directory instead
mkdir -p ~/.local/bin
mv bd ~/.local/bin/
export PATH="$HOME/.local/bin:$PATH"
```

### Antivirus flags bd as malware

Kaspersky, Windows Defender, and others sometimes flag `bd` as a generic
trojan. Go binaries can trigger false positives from antivirus
heuristics. Keep the file quarantined and verify its SHA256 checksum against the
[GitHub release page](https://github.com/gastownhall/beads/releases) before
adding an exclusion. See [Antivirus False Positives](/reference/antivirus) for
per-vendor instructions.

## Database Issues

### Database not found

Check `bd where` first. For a fresh Git clone, [preview bootstrap](/getting-started/sync-setup#cloning-to-a-new-computer).

```bash
# Initialize beads only for a new database
bd init

# Or point bd at an existing .beads directory
BEADS_DIR=/path/to/.beads bd list
```

### "embedded Dolt cannot use HOME=... for its global configuration"

In embedded mode, Dolt keeps its global configuration in
`.dolt/config_global.json` under `DOLT_ROOT_PATH` when that is set, and under
`HOME` otherwise. When Dolt cannot use that directory, every command on the
workspace, `bd init` included, stops with this error, which names the
variable and the path. That happens when `HOME` is missing (Dolt never
creates it), when `DOLT_ROOT_PATH` is missing and cannot be created, when
the directory is a regular file or is read-only without a `.dolt` directory
inside, or when its `.dolt/config_global.json` cannot be read or is not
valid JSON:

```text
Error: embedded Dolt cannot use HOME=/nonexistent/home for its global configuration: ...; no database was opened; the store is unchanged; ...
```

`bd --json` writes the same message as `error`, the remedy as `hint`, and
`dolt_root_source` (`HOME`, `DOLT_ROOT_PATH`, or `account_home` when `HOME`
is unset) and `dolt_root` (the path). Nothing in the store is touched, and bd
does not create the directory for you.

Earlier releases reported the same cause as
`Error 1049: database not found` on a healthy store, and `bd init` could
panic. Do not run `bd init` or restore a backup over it: the data is intact.

```bash
# Point HOME at a writable directory
HOME=/path/to/writable/home bd list

# Or give Dolt its own writable root and keep HOME as it is
export DOLT_ROOT_PATH=/path/to/writable/dolt-root
bd list
```

When the cause is the file itself, a hand-edited `config_global.json` that
is not valid JSON (`invalid character ...`, `unexpected end of JSON input`)
or one this account cannot read, fix the file or its permissions, or remove
it: Dolt writes a fresh one on the next command. Pointing `HOME` or
`DOLT_ROOT_PATH` elsewhere also works, but leaves your Dolt settings behind.

Set `DOLT_ROOT_PATH` in the environment (your shell profile, the service
unit, or the CI job), not in `.beads/.env`: bd ignores `DOLT_ROOT_PATH`
there, as it does every `DOLT_*` key other than `DOLT_REMOTE_USER` and
`DOLT_REMOTE_PASSWORD`.

### Missing metadata.json: bd refuses to open, or picked the wrong database

In 1.4.0 and 1.4.1, losing `.beads/metadata.json` can make Beads open a new,
empty database named `beads` beside your original. Preserve both.
[Restore the metadata](/reference/configuration#missing-metadata-json)
from a known-good copy before opening the workspace again.

### metadata.json names a database that is not there

Embedded mode opens the `.beads/embeddeddolt/` directory that `dolt_database`
in `.beads/metadata.json` names. When the workspace holds other databases but
not that one, Beads refuses to open it and lists the ones it holds. Releases up
to 1.4.2 create an empty database of that name instead, so `bd list` reports
"No issues found". Set `dolt_database` to the database that holds your issues,
or restore the file from a known-good copy. If `BEADS_DOLT_SERVER_DATABASE` is
set, it overrides `dolt_database`: correct or unset it.

If `metadata.json` is right and the local store is the old one, for example
after a teammate re-initialized the project, leave the file alone. Move the
whole `.beads/embeddeddolt/` directory out of `.beads/`, not only the database
inside it, and keep it until you have checked the result. Then run
`bd bootstrap --dry-run` to see what it would restore from, and `bd bootstrap`
to rebuild the store.

### Database locked

Let active operations finish and close any clients still using the database.
Coordinate a shared server restart with its users.

```bash
# Find running bd processes
ps aux | grep bd

# Try again
bd list
```

<Warning>
Do NOT remove files inside `.dolt/` directories (including `noms/LOCK`).
These are Dolt-internal files — removing them can cause unrecoverable data
corruption. Dolt manages these files itself.
</Warning>

For high-concurrency scenarios (multiple agents), server mode
(`bd init --server`) handles concurrent access natively via `dolt sql-server`.

### `bd init` refuses to run

`bd init` and `bd dolt` refuse operations that could destroy local or remote
history, printing a pattern code such as `init-local-exists` or
`pk-fork-refused`. Each code has a runbook — see
[Recovery Playbooks](/recovery/init-safety). [Back up the database](/getting-started/upgrading#back-up-first-with-the-binary-you-have-now)
before considering reinitialization.

### Corrupted database

Distinguish **logical consistency issues** (ID collisions, wrong prefixes)
from **physical database corruption** (disk failures, power loss, filesystem
errors).

Logical consistency issues are not corruption. In server mode, preview repairs before applying them with `bd doctor --fix`:

```bash
bd doctor --dry-run
```

Embedded mode runs only `bd doctor --check=artifacts`, `--check=conventions`
and `--check=pollution`.

Physical corruption needs recovery, not repair: `bd doctor --fix` does not
rebuild a damaged store. Follow
[Engine won't open](/recovery/database-corruption#engine-wont-open): preserve
the damaged store and its configuration first, then recover into a fresh store
from a Dolt remote, a Dolt-native backup, or a JSONL export.

In releases after v1.3.2, the `bd doctor --fix` repairs that replace a
database (automatic integrity recovery and the repo fingerprint fix's
"Reinitialize database" choice) accept only a database path from
`metadata.json` that lies under the workspace's `.beads` directory as written,
or the location `BEADS_DOLT_DATA_DIR` selects. A `dolt_data_dir` or `database`
outside `.beads`, at `.beads` itself, a symlinked database, or a path that
escapes through a symlinked directory is refused before anything is backed up
or deleted. To repair such a workspace, point the metadata back under `.beads`
or select the real store explicitly with `BEADS_DOLT_DATA_DIR`, or recover by
hand as above. A `.beads` that is itself a symlink to external storage stays
supported and needs no workaround.

### Dolt journal corruption after restart

**Symptom (server mode):** After a system restart, `bd` reports that the Dolt
server started but is not accepting connections, and `.beads/dolt-server.log`
contains:

```text
possible data loss detected in journal file at offset ...: corrupted journal
```

**Symptom (embedded mode):** There is no server or server log. Every `bd`
command fails while opening the database with the same `corrupted journal`
error, even with no other `bd` process running. Bare `bd doctor` is not
supported in embedded mode, so do not wait for it to diagnose this.

**Cause:** Dolt detected damaged journal blocks after an unclean shutdown or an
interrupted write. This is not the same as a stale PID, stale port, or stale
lock file. `bd` will not run Dolt's data-loss repair mode automatically, and
`bd doctor --fix` does not rebuild the journal.

**Safe recovery:** follow
[Engine won't open](/recovery/database-corruption#engine-wont-open). Preserve
the damaged store and its configuration first, then recover into a fresh store
from a current remote (`bd bootstrap --dry-run`), a Dolt-native backup, or a
JSONL export. Keep the original until you verify the recovered issues.

If the remote may be stale, keep the corrupt directory for forensics and
inspect it with `dolt fsck` before considering
`dolt fsck --revive-journal-with-data-loss`. Only use the revive path after
reviewing Dolt's data-loss warning.

### `failed to import: issue already exists`

Check that the export belongs to this project. Preview the [import](/cli-reference/import) before changing any issues:

```bash
bd import --dry-run issues.jsonl
```

### Imported children whose parent is gone

Bootstrapping from JSONL or pulling hierarchical issues (e.g., `bd-abc.1`) can
land children whose parent `bd-abc` no longer exists — typically after
`bd delete` on a parent, a branch merge where one side deleted it, or an
incomplete import.

Import accepts these orphans rather than failing, so the children still arrive
and stay usable. Recreate the parent (or close out the orphaned children) once
the import finishes.

**Prevention:** use `bd delete --cascade` to also delete children, and review
children first with `bd children <parent-id>`.

### Old data returns after reset

`bd admin reset --force` only removes **local** beads data. Old issues can
return from configured Dolt remotes or from other machines that push after
you reset. Check `bd dolt remote list` and coordinate with the other
writers. For an isolated experiment, use a new project with no remote.

### `bd` shows 0 issues but the database has data

**Symptom (server mode):** All `bd` commands return empty results even though
your data exists.

**Cause:** `bd` is connecting to a different Dolt server or database than
expected — an empty "shadow" database on the wrong server.

**Diagnosis:**

```bash
# Check what mode and server bd is using
cat .beads/metadata.json | grep -E "dolt_mode|dolt_server_port"

# Run server-mode health checks
bd doctor --server

# Confirm what the connected database contains
bd sql 'SELECT COUNT(*) FROM issues'
```

**Fix:** ensure your Dolt server is running from the correct data directory
and that `metadata.json` points at the right server and port. If a stale
`.beads/dolt/` directory exists alongside an external-server configuration,
it can shadow the real database — confirm your real data lives on the server
before removing the stale directory.

### Configured server unreachable (auto-start disabled)

**Symptom (server mode):** commands fail with "Dolt server unreachable at
127.0.0.1:3307", and bd says that `dolt_server_port` (or
`BEADS_DOLT_SERVER_PORT`, or the legacy `BEADS_DOLT_PORT`) declares that
server externally managed, so it did not start one.

**Cause:** When `metadata.json` has an explicit `dolt_server_port`, or the
environment sets `BEADS_DOLT_SERVER_PORT` or `BEADS_DOLT_PORT`, bd treats the
server as externally managed and intentionally disables auto-start — spawning a different server
would create a shadow database. A `dolt_server_port` does so even when
`config.yaml`'s `dolt.port` chose the port; bd then says the setting declares
this workspace's server externally managed without claiming it names the
endpoint. After a command reaches the server, bd records its port in
`.beads/dolt-server.port`, which outranks `dolt_server_port`. `bd dolt set
port` leaves that file alone, so when the file chose the port bd names it:
remove it and bd falls back to the next configured port: `dolt_server_port`,
unless `config.yaml`'s `dolt.port` or the data directory's `listener.port`
names another. When one of those names the file's own port, removing the
file changes nothing, so bd does not name it.

**Fix:** start the server that should be listening there, with its own data
directory. Unless that server is bd's own over `.beads/dolt` (for example one
you started with `bd dolt start` after `bd dolt set port`), `bd dolt start` is
not it: it would start one of bd's own over `.beads/dolt` on the same port.

```bash
dolt sql-server --host 127.0.0.1 --port 3307 --data-dir /path/to/your/dolt/data
```

If you want auto-start behavior, remove `dolt_server_port` from
`.beads/metadata.json`, and unset `BEADS_DOLT_SERVER_MODE` or a port variable
if one also declares the server externally managed.

### Port conflicts with multiple projects

**Symptom (server mode):** Commands in a second project fail or connect to the
wrong database, and multiple `dolt sql-server` processes are running.

**Cause:** Each server-mode project starts its own Dolt server by default,
which can conflict on machines with many projects.

**Fix:** Enable shared server mode so all projects use a single Dolt server:

```bash
# Option 1: Machine-wide (add to ~/.bashrc or ~/.zshrc)
export BEADS_DOLT_SHARED_SERVER=1

# Option 2: Per-project
bd config set dolt.shared-server true
```

Changing the setting does not move existing data. [Back up](/getting-started/upgrading#back-up-first-with-the-binary-you-have-now) and plan the move before switching an existing project.

**Verify:** `bd dolt status` from any project should show the same server,
port 3308, and `~/.beads/shared-server/` as the data directory.

### Multiple databases detected warning

bd warns when it finds more than one `.beads` directory in your directory
hierarchy, marking the one in use with `▶` (usually the closest to your
current directory). Multiple databases risk working in the wrong one or
tracking the same work twice.

- **Nested projects (intentional):** this is supported — just note which
  database is active, or pin it explicitly.
- **Accidental duplicates:** export from the unwanted database
  (`bd export -o issue-export.jsonl`), then remove its `.beads` directory.
- **Override selection:**

  ```bash
  # Point bd at a specific .beads directory (recommended)
  export BEADS_DIR=/path/to/.beads

  # Legacy method (deprecated, points at the database file directly)
  export BEADS_DB=/path/to/db
  ```

### Circuit breaker: "server appears down, failing fast"

**Symptom (server mode):** Every `bd` command fails with
`dolt circuit breaker is open: server appears down, failing fast (cooldown 30s)`,
persisting across repeated invocations.

**Cause:** The circuit breaker tripped after repeated connection failures.
Its state lives in a file under `/tmp/beads-circuit/` (named
`beads-dolt-circuit-<host>-<port>[-<db>].json`, keyed on host:port) and is
shared across all `bd` processes. Once tripped, all commands to that host:port
are rejected until a successful probe resets it.

For beads-managed local servers, `bd dolt status` reports from the server's
PID file — a "running" status does not guarantee the server is actually
accepting connections on the expected port.

**Diagnosis:**

```bash
# Check circuit breaker state
cat /tmp/beads-circuit/beads-dolt-circuit-*.json

# Check if the Dolt server is actually listening
lsof -i :<port>

# Compare the configured port with what's running
cat .beads/metadata.json | grep port
```

**Fix:** Confirm the server is listening on the configured port and retry
after the circuit breaker cools down. Coordinate any restart with other users.

On macOS, `/tmp` is a symlink to `/private/tmp`, which is not always cleared
on restart — the state file can persist across reboots.

## Dolt Server Issues

### Server not starting

```bash
# Check server health
bd doctor --server

# Check server logs (server mode; embedded mode runs in-process, no server log)
cat .beads/dolt-server.log

# Restart the server
bd dolt stop
bd dolt start
```

### Version mismatch

Check `bd version` on every client. If the schema is newer than the CLI,
stop the old clients. If it's older, [plan the migration](/getting-started/upgrading).
Restarting a server alone won't resolve a schema mismatch.

### "bd requires dolt 2.6.0 or newer" error

`bd` refuses to run against Dolt older than **2.6.0** outside embedded mode.
The error names what it checked and the version it found, for example:

```
dolt sql-server at 127.0.0.1:3307 is version 2.5.1, but bd requires dolt 2.6.0 or newer outside embedded mode. Upgrade dolt to 2.6.0 or newer, then restart the server on it: ...
```

- **`dolt binary "<path>"`**: `bd dolt start`, server-mode auto-start,
  managed proxied-server mode, a CLI clone (`bd bootstrap`, `bd init
  --remote`), a push, pull or fetch through the `dolt` CLI (prefixed
  `dolt push:` and so on) or the remote-repo cache (`bd create --repo
  <url>`, `bd repo sync`) found an old `dolt` CLI. Managed
  proxied-server mode finds it via `BEADS_DOLT_BIN` or PATH (in that order —
  see [Environment Variables](/reference/configuration#environment-variables));
  the others use PATH. Install the pinned version and update PATH, or point
  `BEADS_DOLT_BIN` at the new binary.
- **`dolt sql-server at <address>`** (or **behind the bd proxy**): the
  server `bd` connected to is old, whether `bd` started it or not. Upgrade
  the `dolt` binary that server runs and restart it: `bd dolt stop` then
  `bd dolt start` for a server `bd` manages, or `bd dolt stop` alone in a
  managed proxied-server workspace, whose proxy starts its server again on
  the next command (`bd dolt start` is refused there). For an external or
  shared server, whoever runs it has to upgrade it; back it up first, and
  treat the upgrade as one-way.

Install the pinned version — see
[Which Dolt version to install](/architecture/dolt#which-dolt-version-to-install)
— rather than `latest`: the pin is the release measured clean for a
[separate data-operation defect](/architecture/dolt#which-dolt-version-to-install),
and `releases/latest` can move to an unmeasured release. There is no
override. `bd doctor --server` reports the server's version against the
same minimum. `bd doctor`, `bd doctor --fix` included, is exempt from it:
its checks and repairs that use their own connection still run against an
older server. Its checks that open the workspace's store fail: the
✖ Database and Permissions errors only point at `bd dolt status` (which
shows a healthy server), and this error itself appears in the ⚠ checks
further down (Peer Connectivity, Sync Staleness, Federation Conflicts,
Dolt Mode).
Releases before 2.6.0 also have known defects, which that page measures:

- Dolt 2.4.0 through 2.4.2 return no row for an ungrouped `MAX` or `MIN` over
  an unmatched primary-key prefix (dolthub/dolt#12093).
- Dolt before 2.4.0 has a join bug that returns wrong results
  (dolthub/dolt#11886).
- Dolt before 2.3.3 cannot write to a database holding a descending index
  column (dolthub/dolt#11746). Every database `bd` creates in embedded mode
  holds one, and so does any database whose schema a `dolt sql-server` 2.3.3
  or newer created. On such a database an `UPDATE` or `DELETE` on `issues`,
  which `bd create` and `bd update` both run, fails with
  `cannot add or update a child row: a foreign key constraint fails` on
  `fk_comp_snap_issue`. Other writes and `information_schema` queries fail
  with `table has unknown fields`.

Managed proxied-server mode caches a passing probe (keyed by the binary's
path, size, and mtime, in the user cache directory), so day-to-day `bd` use
does not fork `dolt version` on every command. A refusal is never cached:
while the binary is refused, every command runs `dolt version` again, so the
first command after an upgrade runs. That includes an upgrade behind a
version manager's shim or a `BEADS_DOLT_BIN` wrapper script, whose own file
does not change.

A version `bd` cannot determine is not refused. If the probe can't parse
`dolt version`'s output at all (most commonly a dev/custom build with
non-standard version output), proxied-server mode warns
(`could not verify dolt version`, at most once a day) and still starts, and
`bd dolt start` launches it; a server whose `dolt_version()` does not answer
with a version is used without the check (logged under `BD_DEBUG`). In
proxied-server mode a genuinely missing or broken `dolt` binary (not found,
not executable, or the probe itself fails/times out) is a hard error.

### Prefix routing: "proxy server store needs to be uow provider"

A lookup routed through the orchestrator's `routes.jsonl` prefix routes
fails with this error when the rig that owns the prefix is itself running in
proxied-server mode — routed reads cannot open a proxied-server rig. In an
all-proxied shared-server topology that applies to every routed target, so
cross-rig bead gates and a plain `bd show <routed-id>` both dead-end here.

Run the command from the owning rig's own workspace instead, where the ID
resolves locally rather than through a route. Tracked in
[#5861](https://github.com/gastownhall/beads/issues/5861).

## Sync Issues

### Changes not syncing

```bash
# Push to the configured Dolt remote
bd dolt push

# Check hooks
bd hooks list
```

### Recovery from backup

Stop writers and preserve the current database separately before
[restoring a backup](/recovery/upgrade#restore-a-backup). A pull brings
in remote history and can merge it with local work.

### Merge conflicts

Dolt merges at the cell level. Concurrent changes can conflict when they
touch the same field of the same issue.

```bash
# Inspect conflicts before resolving them
bd conflicts list
bd conflicts show
```

See [Merge Conflicts](/recovery/merge-conflicts) for the full runbook.

### Push logs "conjoin of database failed" over SSH

**Symptom:** `bd dolt push` to a `git+ssh://` remote prints this error and then
reports the push complete:

```
conjoin of database failed with error: kex_exchange_identification: read: Connection reset by peer
```

The pushed data does reach the remote, but the remote's table files keep
accumulating and `bd dolt pull` gets slower with every push.

**Cause:** after a push, Dolt compacts (*conjoins*) the remote's table files.
Older Dolt opened a separate SSH connection for each table file it conjoined,
all at once. A burst larger than the SSH server's `MaxStartups` limit gets its
excess connections dropped before authentication, so the compaction fails
while the push itself succeeds, and the next compaction has even more files
to merge. This is a known cause in affected Dolt versions, not an explanation
for every SSH connection reset. Tracked in beads
[#6359](https://github.com/gastownhall/beads/issues/6359) and upstream
[dolthub/dolt#11739](https://github.com/dolthub/dolt/issues/11739); fixed by
[dolthub/dolt#11742](https://github.com/dolthub/dolt/pull/11742) and
[dolthub/dolt#11745](https://github.com/dolthub/dolt/pull/11745).

**Fix:** upgrade the Dolt engine that runs the push. Both fixes shipped in
Dolt 2.3.3. Which engine that is depends on how `bd` runs Dolt:

- **Embedded mode**: the push runs on the Dolt engine linked into `bd`
  itself, so only a `bd` build linking a fixed engine fixes it. The engine in
  beads v1.3.4 predates the fix and is affected; beads `main` already links
  Dolt 2.6.0, which carries it. Upgrading a standalone `dolt` binary does not
  replace the embedded engine.
- **Server mode or an external Dolt**: git-protocol pushes and pulls run
  through the `dolt` CLI and the `dolt sql-server`, not the engine inside
  `bd`. Install the supported version from
  [Which Dolt version to install](/architecture/dolt#which-dolt-version-to-install)
  for both, then restart the server on the new binary. A `dolt` already at
  2.3.3 or newer is not affected, whatever the `bd` version. The 2.6.0
  minimum in the `"bd requires dolt 2.6.0 or newer"` entry above does not
  catch a `dolt` whose version `bd` cannot determine, so check
  `dolt version` yourself.

**Workaround until you can upgrade:** if you administer the SSH server the
remote lives on, raise `MaxStartups` in its `sshd_config` and reload the SSH
service. The reporter of #6359 got compaction working again with
`MaxStartups 100:30:200`; treat that as one reported example, not a setting
guaranteed to be enough, since a larger burst can still exceed it. A Git host
you do not administer cannot be tuned this way. Upgrading remains the
permanent fix.

## Git Hook Issues

### Hooks not running

```bash
# Check if installed
ls -la .git/hooks/

# Reinstall
bd hooks install
```

### Hook errors

```bash
# Check hook script
cat .git/hooks/pre-commit

# Run manually
.git/hooks/pre-commit
```

### Hooks run a different bd than your shell

**Symptom:** commits warn `beads: pre-commit export warning: exit status 1`
(sometimes after an error such as `check wisps table … table has unknown
fields`), or, on `main`, `bd hooks install` / `bd init` prints
`⚠ Git hooks run the bd that PATH selects, a different file from this bd` or
`⚠ Git hooks run bd from PATH, but PATH has no bd`.

**Cause:** installed hooks start `bd` by name, so they run whichever `bd` the
hook's shell finds first on `PATH`. Git, an IDE, or a GUI client can start
hooks with a different `PATH` than your terminal, and an older `bd` there
cannot open a database a newer `bd` wrote. The quoted `check wisps table` /
`table has unknown fields` chain comes from older 1.0.x-era `bd` code that
current `bd` no longer contains, so seeing it only from git means an old
binary is being selected. A generic `Error 1105` by itself does not prove
that; compare the selected binaries as shown below.

Once the hook is running, its `bd export` and `bd import` steps run the same
`bd` as the hook itself. The hook's first `bd` is still found on `PATH`: the
hooks stay portable and pin no machine-specific path, so no update to `bd`
can repair a stale `bd` the hook's `PATH` already selects. Fix the selection.

**Check:** compare the `bd` you run with the one the hook shell selects:

```bash
# Your interactive bd: path and version
command -v bd
bd version

# Every bd on PATH, in order
type -a bd          # or: which -a bd

# What a git hook's shell selects
sh -c 'command -v bd; bd version'

# The same check under git's own environment
git -c alias.bdcheck='!command -v bd; bd version' bdcheck
```

If the paths or versions differ, the hooks run the other one.

**Fix:** upgrade or remove the stale `bd` (see
[Wrong version of bd running](#wrong-version-of-bd-running)), or put the
directory of the `bd` you use first on the `PATH` your git client starts with.
For a GUI client, that is the `PATH` of its login environment, not your shell
startup file. Then run `bd hooks install` again: it prints no warning once
`PATH` selects this `bd`, a link to it, or a launcher installed beside it (as
an npm install's `bd` is). A wrapper script or shim in another directory, such
as a version manager's, is a different file, so it still draws the warning
even when it runs this `bd`; the version check above tells the two apart.

**Skipped export or failed export?** The pre-commit export runs only when
`export.auto` is on and the commit stages a path under `.beads/`. A commit of
code alone skips it silently and leaves `.beads/issues.jsonl` unchanged; that
is expected. A `beads: pre-commit export warning: …` line means the export did
run and its `bd export` child failed, often because it could not open the
database. To see which happened, run the commit with debug logging:

```bash
BD_DEBUG=1 git commit ...
# pre-commit: skipping JSONL export — no staged .beads paths   <- skipped
# pre-commit: exporting JSONL to …                             <- ran
```

### Hook timeout kills chained pre-commit hooks

**Symptom:** After `bd hooks install`, chained hooks (eslint, prettier, ruff,
etc.) stop running. In 1.4.0 and 1.4.1 every hook prints
`beads: hook '<hook>' timed out after 300s — continuing without beads`
and git proceeds. On `main`, a commit or push with chained hooks fails with:
`beads: hook 'pre-commit' timed out after 300s; chained hook <path> is not known to have passed, so the hook refuses`.
There, hooks without a gate to protect (`post-merge`, `post-checkout`,
`prepare-commit-msg`, or a gate hook with no chained hook) instead warn
`timed out after 300s — continuing without beads` and let git proceed.

**Cause:** The beads hook shim wraps `bd hooks run` with an OS-level timeout.
Since `bd hooks run` chains to your original hook internally, the timeout
covers both beads' own work and your entire hook pipeline. On `main`, when the
deadline expires on a `pre-commit` or `pre-push` hook with a chained hook, the chained
hook's result is unknown (it may already have passed before beads hung), so the
hook exits with the timeout helper's status (124 or 142) rather than letting an
unchecked commit or push through.

**Fix:** Increase the timeout (default 300 seconds):

```bash
# Add to ~/.bashrc or ~/.zshrc
export BEADS_HOOK_TIMEOUT=600  # 10 minutes (in seconds)
```

To skip hooks for one operation on purpose, use `git commit --no-verify` or
`git push --no-verify`.

The value must be a positive whole number of seconds. Invalid values and zero
warn and fall back to 300 seconds. Beads accepts `timeout` or `gtimeout` only
when a successful version probe identifies GNU coreutils or uutils coreutils;
native Windows `timeout.exe` is not compatible. If neither a coreutils timeout
nor Perl is available, the hook warns that it is running directly without a
deadline.

Both helpers send `TERM` to `bd` and its process group, so the deadline also
stops your chained hook. The Perl fallback runs `bd` in a process group of its
own and sends the group `KILL` if `bd` is still running two seconds after the
`TERM`. On Git for Windows a coreutils `timeout` (GNU or uutils) is preferred.
A process that ignores `TERM` can outlive the hook. Both helpers run `bd`
outside the terminal's foreground process group, so a chained hook that reads
from the terminal is stopped until the deadline ends it.

Already-installed hook sections are not refreshed automatically. After upgrading
to a version that changed the timeout probe — the name-only check, the uutils
coreutils banner, or the Perl fallback that could not stop `bd`
([#7753](https://github.com/gastownhall/beads/issues/7753)) — run
`bd hooks install` once to refresh existing canonical sections.

### Permission denied on git hooks

Git hooks need execute permissions:

```bash
chmod +x .git/hooks/pre-commit
chmod +x .git/hooks/post-merge
chmod +x .git/hooks/post-checkout
```

### Corrupted symlinked `CLAUDE.md`

**Symptom:** Git reports `CLAUDE.md` as a symlink entry (mode `120000`), but
the indexed blob contains multi-line Markdown instead of a one-line symlink
target. On macOS this can make clones or checkouts fail.

This affects repositories corrupted by older setup behavior (fixed in
[#4192](https://github.com/gastownhall/beads/pull/4192)). To repair an
existing bad index entry:

```bash
# Confirm the bad entry: mode 120000 but Markdown content
git ls-files -s CLAUDE.md
git cat-file -p :CLAUDE.md | sed -n '1,5p'

# Convert the blob to a regular tracked file without changing content
sha=$(git rev-parse :CLAUDE.md)
git update-index --cacheinfo 100644,$sha,CLAUDE.md
git checkout-index -f -- CLAUDE.md

# Verify: first column should now be 100644
git ls-files -s CLAUDE.md
git diff -- CLAUDE.md
```

Commit the mode repair after review.

### "Branch already checked out" or unexpected `.git/beads-worktrees/`

Older beads versions created hidden git worktrees for a removed sync-branch
feature; leftovers can lock branches (`fatal: 'main' is already checked out
at .../beads-worktrees/...`). Locate the worktree and save any changes first:

```bash
git worktree list
```

See [Worktrees: Legacy Cleanup](/reference/worktrees#legacy-cleanup).

## Dependency Issues

### `bd ready` shows nothing but I have open issues

Those issues probably have open blockers:

```bash
# See blocked issues
bd blocked

# Show the dependency tree (default max depth: 50)
bd dep tree <issue-id>
bd dep tree <issue-id> --max-depth 10

# Remove a blocking dependency if needed
bd dep remove <from-id> <to-id>
```

Check its status, deferral and parent before changing dependencies.
If the queue looks wrong after an upgrade, [check blocked flags](/getting-started/upgrading#repair-blocked-flags-after-migrating).

### Circular dependencies

bd prevents dependency cycles, which break ready work detection:

```bash
# Detect cycles
bd dep cycles

# Remove one dependency
bd dep remove bd-A bd-B
```

See [Circular Dependencies](/recovery/circular-dependencies) for the full
runbook.

### Dependencies not showing up

```bash
# Show full issue details including dependencies
bd show <issue-id>

# Visualize the dependency tree
bd dep tree <issue-id>
```

Different dependency types have different meanings — `blocks` gates
ready work. See [Dependencies](/core-concepts/dependencies).

## Performance Issues

### Slow queries

```bash
# Check database stats
bd stats

# Check on-disk size
du -sh .beads/embeddeddolt   # embedded mode (default)
du -sh .beads/dolt           # server mode

# Preview compaction candidates
bd admin compact --auto --dry-run

# Export candidates for review
bd admin compact --analyze
```

Consider splitting very large projects into multiple databases:

```bash
cd ~/project/component1 && bd init --prefix comp1
cd ~/project/component2 && bd init --prefix comp2
```

### High memory usage

```bash
# Preview Dolt garbage collection for disk space, not RAM
bd admin compact --dolt --dry-run
```

If this or `bd flatten` stops with `Error 1105 (HY000): context canceled`,
see [Storage reclaim fails with "context canceled"](#storage-reclaim-fails-with-context-canceled)
below.

### Storage reclaim fails with `context canceled`

In older releases `bd flatten` finishes by hard-resetting `main` onto a
temporary branch, as does the Dolt-history compaction, `bd compact`, in v1.3.2
and earlier (builds with the fixes listed in the CHANGELOG use a soft reset,
which this does not affect); the merge-settle path behind `bd dolt pull` / `bd sync` falls back
to a hard reset when it abandons a merge. On Dolt 2.3.x a few percent of freshly created databases come up with
`CALL DOLT_RESET('--hard')` broken for the life of the server process, so on
an affected database those commands stop with:

```
Error 1105 (HY000): context canceled
```

Nothing else looks wrong — ordinary queries, commits, soft resets,
`CALL DOLT_CLEAN()` and `CALL DOLT_CHECKOUT('.')` all still work — so the
problem only shows up when something needs a hard reset. Confirm with the
check in
[Which Dolt version to install](/architecture/dolt#which-dolt-version-to-install),
which also covers the fix: restarting `dolt sql-server` clears it for now,
and installing the pinned Dolt version keeps it clear.

This applies to server and proxied-server mode, which use the standalone
`dolt` CLI. Embedded mode links its own Dolt engine at the version pinned in
`go.mod` and is not affected by which `dolt` CLI is on your PATH.

## Agent Issues

### Agent creates duplicate issues

Agents may not realize an issue already exists. Prevention strategies:

- Have agents search first: `bd list --json | grep "title"`
- Label auto-created issues: `bd create "..." -l auto-generated`
- Consolidate duplicates: `bd duplicate <dup-id> --of <canonical-id>` closes
  the duplicate with a reference to the canonical issue

### Agent gets confused by complex dependencies

Simplify the dependency structure:

```bash
# Check for overly complex trees
bd dep tree <issue-id>

# Remove unnecessary dependencies
bd dep remove <from-id> <to-id>

# Use labels instead of dependencies for loose relationships
bd label add <issue-id> related-to-feature-X
```

### MCP server not working

```bash
# Verify the MCP server is installed
pip list | grep beads-mcp

# Check MCP configuration (Claude Desktop on macOS)
ls -l ~/Library/Application\ Support/Claude/claude_desktop_config.json

# Test that the CLI itself works
bd version
bd ready
bd doctor
```

See [MCP Server](/integrations/mcp-server) for setup and configuration.

### Sandboxed environments (Codex, Claude Code, etc.)

Sandboxes that restrict process and network permissions can prevent bd from
controlling a Dolt server, causing persistent "database out of sync" errors
or `bd dolt stop` failing with "operation not permitted".

bd auto-detects sandboxed environments and prints
`Sandbox detected, using direct mode`. If auto-detection fails, pass the
global `--sandbox` flag explicitly:

```bash
bd --sandbox ready
bd --sandbox create "Fix bug" -p 1
```

Sandbox mode disables Dolt auto-push so bd works without server control or
network access. Sync manually once outside the sandbox:

```bash
bd dolt push
```

If results look stale, compare `bd where` and `bd version` inside and
outside the sandbox before syncing.

## Platform-Specific Issues

### Windows: Path issues

```pwsh
# Check if bd.exe is in PATH
where.exe bd

# Add Go bin to PATH (permanently)
[Environment]::SetEnvironmentVariable(
    "Path",
    $env:Path + ";$env:USERPROFILE\go\bin",
    [EnvironmentVariableTarget]::User
)

# Reload PATH in current session
$env:Path = [Environment]::GetEnvironmentVariable("Path", "User")
```

### Windows: Firewall blocking the Dolt server

In server mode, the Dolt server listens on loopback TCP. Allow `bd.exe`
through Windows Firewall: Windows Security → Firewall & network protection →
"Allow an app through firewall" → add `bd.exe` for Private networks.

### Windows: Controlled Folder Access blocks `bd init`

**Symptom:** `bd init` hangs indefinitely with high CPU usage, and CTRL+C
doesn't work. Controlled Folder Access may block bd without showing a
notification, making this hard to diagnose without the `-v` flag:

```pwsh
bd init -v
# Error: failed to create .beads directory: mkdir .beads: The system cannot find the file specified
```

**Solution:** Whitelist `bd.exe`: Windows Security → Virus & threat
protection → Ransomware protection → Controlled folder access → "Allow an
app through Controlled folder access" → browse to `bd.exe` (typically
`%USERPROFILE%\go\bin\bd.exe`). Then retry `bd init`.

### Windows: `ENOENT` when a Node program spawns `bd`

**Symptom:** An editor extension, MCP server, or script that shells out to
`bd` fails on Windows with `spawn bd ENOENT`, even though `bd` runs fine in
the same terminal.

The npm package installs `bd` as a generated `bd.cmd` shim, not as an
executable named `bd`. Node's `execFile()` and `spawn()` run their target
directly instead of through a shell, so they never apply the `PATHEXT`
resolution that finds `bd.cmd` — and a batch file is not directly executable
in the first place.

**Solution:** Name the shim explicitly and give it a shell:

```js
const { execFile } = require('node:child_process');

const isWindows = process.platform === 'win32';

execFile(
  isWindows ? 'bd.cmd' : 'bd',
  ['ready', '--json'],
  { shell: isWindows },
  (err, stdout) => { /* ... */ },
);
```

To avoid a shell — and the argument quoting that comes with it — spawn the
native binary the shim wraps, at `node_modules/@beads/bd/bin/bd.exe`.

### Windows: `/tmp` paths silently land in the drive root

**Symptom:** A `bd` command given a `/tmp/...` path reports success, but
the file is not where you look for it — it was written to `C:\tmp\...`.

`bd.exe` is a native Windows binary and does not share Git Bash's emulated
POSIX filesystem. When a literal `/tmp/...` string reaches `bd`, it resolves
against the current drive root.

In a default interactive Git Bash this usually does *not* happen — Git for
Windows converts standalone POSIX-path arguments to Windows paths before
`bd.exe` sees them. The trap appears when that conversion is out of play:

- `MSYS_NO_PATHCONV=1` or `MSYS2_ARG_CONV_EXCL` is set (common in
  Docker-heavy environments)
- the path comes from a config value or a file, not a command-line argument
- `bd` is spawned by a non-MSYS parent — a Node script, editor extension,
  or MCP server — which passes the string through verbatim:

```js
// From Node on Windows: no path conversion happens
execFile('bd.cmd', ['export', '-o', '/tmp/issues.jsonl'], { shell: true }, ...);
// bd writes C:\tmp\issues.jsonl — and exits 0
```

**Solution:** Hand `bd` a Windows path — `os.tmpdir()` from Node,
`"$(cygpath -w /tmp)\issues.jsonl"` from Git Bash scripts. This applies to
any path argument, including `--db` and config values.

### macOS: Gatekeeper blocking execution

1. Verify the downloaded binary checksum matches the release `checksums.txt`.
2. If you used `scripts/install.sh`, note that macOS ad-hoc re-signing is
   opt-in (`BEADS_INSTALL_RESIGN_MACOS=1`).
3. Approve the binary:

```bash
# Remove quarantine attribute
xattr -d com.apple.quarantine /usr/local/bin/bd

# Or: System Preferences → Security & Privacy → General → "Allow anyway"
```

## Debug Environment Variables

bd supports environment variables for debugging specific subsystems. Enable
them when troubleshooting or when requested by maintainers.

| Variable | Purpose | Output |
|----------|---------|--------|
| `BD_DEBUG` | General debug logging | stderr |
| `BD_DEBUG_RPC` | RPC communication between CLI and Dolt server | stderr |
| `BD_DEBUG_SYNC` | Sync and import timestamp protection | stderr |
| `BD_DEBUG_ROUTING` | Issue routing and multi-repo resolution | stderr |
| `BD_DEBUG_FRESHNESS` | Database file replacement detection | server log |

Set any of them to `1` to enable; `unset` to disable.

```bash
# General debugging
BD_DEBUG=1 bd ready

# Capture debug output to a file
BD_DEBUG=1 bd dolt push 2> debug.log

# Sync timestamp protection, e.g.:
# [debug] Protected bd-123: local=2024-01-20T10:00:00Z >= incoming=2024-01-20T09:55:00Z
BD_DEBUG_SYNC=1 bd dolt push

# Freshness output goes to the server log (server mode), not stderr
BD_DEBUG_FRESHNESS=1 bd dolt start
tail -f .beads/dolt-server.log | grep freshness
```

For multi-repo routing configuration, see [Routing](/multi-agent/routing).

## Getting Help

### Debug output

```bash
bd --verbose list
```

### Logs

```bash
# Server mode (embedded mode runs in-process, no server log)
cat .beads/dolt-server.log
```

### System info

```bash
bd info --json
```

### File an issue

```bash
# Include this info
bd version
bd info --json
uname -a
```

Report at: https://github.com/gastownhall/beads/issues — or ask in
[GitHub Discussions](https://github.com/gastownhall/beads/discussions).
