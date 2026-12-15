---
title: Legacy database upgrades
description: Identify SQLite and older Dolt workspaces before choosing a migration path.
---

Inspect `.beads/metadata.json`, `.beads/.local_version` and the data
directories before running a new binary. Preserve the original and back
up server data separately. If the layout is ambiguous, stop and check
which binary and server last wrote to the project.

| What you find | Where to start |
| --- | --- |
| A single SQLite file such as `.beads/beads.db` | [Sealed SQLite bridge](#sealed-sqlite-bridge) |
| A project created with server mode in v0.55.4 through v0.62.0, even without a local data directory | [Historical Dolt](#historical-dolt) |
| `.beads/dolt/` with missing or unclear metadata | [Check the server selection](#check-the-server-selection) |
| A confirmed 1.x server or embedded database | [Upgrade to 1.4.0](/getting-started/upgrading) |

Beads 1.4.0 refuses recognized historical layouts. PostgreSQL and MySQL
backends are unsupported. The SQLite bridge only accepts SQLite sources.

## Check the server selection

A local `.beads/dolt/` can hold a current server database. In 1.4.0,
losing the server selection can open an empty embedded database beside it.
**If issues seem to have disappeared, keep both directories.** Check for
work written to `.beads/embeddeddolt/` before switching back.

Check `dolt_mode` in `metadata.json` and the original project's
`dolt.mode` setting. Compare the server host and environment with a working
client, including `BEADS_DOLT_SERVER_MODE` and `BEADS_DOLT_SHARED_SERVER`.
An IDE or cron job may lack the settings from your terminal. Restore the
known working configuration and verify a familiar issue ID on the original
server. If you can't identify the server, avoid reinitializing the workspace.

## Historical Dolt

For projects from v0.55.4 through v0.62.0, use this path even if the
version file is missing. A version below 1.0 alongside `.beads/dolt/` or
a missing version with an unknown server layout also warrants investigation.
Never use `bd init --force` to bypass a legacy refusal.

First take a native snapshot while every writer is stopped. Restore that
snapshot to a disposable workspace, export it with the verified historical
binary, then import the export into a fresh current project. Keep the original
and snapshot unchanged until the cutover has been reviewed. The SQLite
sealed-copy helper below does not start or manage a Dolt SQL server.

## Sealed SQLite bridge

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
