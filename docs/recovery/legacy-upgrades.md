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
| A confirmed 1.x server or embedded database | [Upgrade to 1.4.1](/getting-started/upgrading) |

Beads 1.4.0 and 1.4.1 refuse recognized historical layouts. PostgreSQL and MySQL
backends are unsupported. The SQLite bridge only accepts SQLite sources.

## Check the server selection

A local `.beads/dolt/` can hold a current server database. In 1.4.0 and
1.4.1, losing the server selection can open an empty embedded database beside it.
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

Stop all writers and take a native snapshot. Follow the
[historical Dolt export and import procedure](/getting-started/upgrading#historical-dolt-server-mode-explicit-migration)
on a disposable copy.

## Sealed SQLite bridge

Stop all writers and keep the original workspace. Follow the
[sealed SQLite bridge procedure](/getting-started/upgrading#one-beads/-db-file-sealed-sqlite-bridge)
to verify the old binary and test the migration in a separate directory.
