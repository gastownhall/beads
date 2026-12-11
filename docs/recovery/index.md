---
title: Recovery Overview
description: Diagnose and resolve common Beads issues
---

This section provides step-by-step recovery procedures for common Beads issues. Each runbook follows a consistent format: Symptoms, Diagnosis, Solution (5 steps max), and Prevention.

## Common Issues

| Issue | Symptoms | Runbook |
|-------|----------|---------|
| Schema Version Mismatch | `bd` refuses with `schema version mismatch: database is at vNN, binary knows up to vNN` | [Accidental v1.2.1 Release](/recovery/accidental-1-2-1-release) |
| Missing events table | `bd create` or `bd import` fails with `table not found: events` on a clone of a v1.2.1-recovered database, while reads and `bd kv set` still work | [Accidental v1.2.1 Release](/recovery/accidental-1-2-1-release#if-events-is-missing-or-empty) |
| Going Back from v65 | A database bd 1.2.x migrated to v65 has to work with bd 1.1.2 again, rebuilt from a full export | [Un-migrate from Schema v65](/recovery/unmigrate-schema-v65) |
| Init Safety Refusals | `bd init` or `bd dolt` refuses with a pattern code like `pk-fork-refused` | [Recovery Playbooks](/recovery/init-safety) |
| Database Corruption | `database is locked` after an interrupted command, or a database that will not open (`corrupted journal`) | [Database Corruption](/recovery/database-corruption) |
| Schema-Encoding Drift | A schema migration stops on a stored value it cannot read (`invalid hash length`, `malformed out-of-band adaptive value`) | [Schema-Encoding Drift](/recovery/schema-encoding-drift) |
| Merge Conflicts | Dolt conflicts during sync | [Merge Conflicts](/recovery/merge-conflicts) |
| Circular Dependencies | Cycle detection errors | [Circular Dependencies](/recovery/circular-dependencies) |
| Sync Failures | `bd dolt push`/`bd dolt pull` errors | [Sync Failures](/recovery/sync-failures) |
| History Bloat | Store grows unbounded; `dolt gc` reclaims nothing | [History Bloat](/recovery/history-squash) |
| Removing beads | Uninstall bd or strip beads from a repo | [Uninstalling](/recovery/uninstalling) |

## Windows: Dolt-Mode Migration Journal

On Windows, the Dolt-mode migration journal (`.beads/dolt-mode-migration.json`) is still synced as a file before it is renamed into place, but bd does not flush its containing directory: Windows cannot sync a directory handle. Other platforms keep that directory flush. This does not resolve the separately tracked Windows migration failures for the sidecar sync ([#6858](https://github.com/gastownhall/beads/issues/6858)) and held-lock cleanup ([#6884](https://github.com/gastownhall/beads/issues/6884)).

## Quick Diagnostic

Before diving into specific runbooks, try these quick checks:

```bash
# Check Beads status
bd status

# Verify Dolt server is running
bd doctor

# Check for blocked issues
bd blocked
```

<Tip>
Most issues can be diagnosed with `bd status`. Start there before following specific runbooks.
</Tip>

## Getting Help

If these runbooks don't resolve your issue:

1. Check the [FAQ](/reference/faq)
2. Search [existing issues](https://github.com/gastownhall/beads/issues)
3. Open a new issue with diagnostic output
