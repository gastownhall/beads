---
title: Sync Concepts
description: Why Dolt is the source of truth for sync and how the JSONL export differs from bd dolt push and pull
---

Beads issue data lives in Dolt. The local Dolt database is the source of truth
for `bd list`, `bd show`, `bd ready`, and every write command.

## The Wire Format

Cross-machine sync uses Dolt remotes:

```bash
bd dolt push
bd dolt pull
```

For normal git-hosted projects, the Dolt remote can be the same `origin` URL
used for source code. Dolt stores issue history under `refs/dolt/data`, separate
from source branches such as `refs/heads/main`.

On new projects, `bd init` auto-detects `git remote get-url origin` and
configures a Dolt remote named `origin`. The first `bd dolt push` publishes
`refs/dolt/data`. Fresh clones should run `bd bootstrap` to clone that Dolt
history. When bootstrap finds `refs/dolt/data` on git origin, it also wires
that origin as the Dolt remote for future `bd dolt push` and `bd dolt pull`.

## What JSONL Is For

`.beads/issues.jsonl` is an export. It exists for viewers, interchange,
and migration. It is not the canonical cross-machine sync channel, and it
is not a database backup: for recoverable database backups use `bd backup`
with the `init` and `sync` subcommands,
and for cross-machine sync use `bd dolt push` / `bd dolt pull`.

Do not use routine `bd import .beads/issues.jsonl` as a replacement for
`bd dolt pull`. JSONL import is upsert-only; it cannot infer that records absent
from an export were deleted, pruned, or simply never exported.

## Export Lag

With `export.auto=true`, the export refreshes after eligible mutating
commands, but `export.interval` (default `60s`) is only a *minimum* time
between refreshes. It is not a staleness deadline: a write inside the window
is skipped and exports only when a later eligible mutating command runs,
or when you export explicitly. Without either, the file can lag the
database indefinitely.

On 1.4.0, refresh with `bd export -o .beads/issues.jsonl` or use
`bd export -o <resolved-path>` if you've configured `export.path`.

**On main after 1.4.0**, `bd doctor --check=export` is the missing-ID staleness detector. It
compares the in-scope store issue IDs against the IDs in the export file —
coverage only: it does not check full record contents and does not validate
a backup. Bare `bd doctor` and `bd doctor --check=artifacts` do not run
this coverage check.

## Hooks

The pre-commit hook refreshes `.beads/issues.jsonl` when `export.auto=true`
**and** the commit stages at least one `.beads/` path — it never refreshes
when the export file itself is staged for deletion. That keeps the export
current for tools when a commit carries beads changes, but it does not push
Dolt history, and it is not a substitute for the explicit refresh above
when no beads path is staged.

The post-merge and post-checkout hooks skip JSONL import when `sync.remote` is
configured. For old projects with no Dolt remote, they may import JSONL as a
compatibility fallback and print a warning that this is not durable sync.

## Repair

Run `bd dolt remote list`. If the list is empty, check for history on
the intended remote before adding it. Follow [Sync setup](/getting-started/sync-setup#existing-projects-without-a-dolt-remote)
on the machine with the authoritative database. Use `bd dolt pull` for
an existing copy of that database and `bd bootstrap` for a fresh clone.
