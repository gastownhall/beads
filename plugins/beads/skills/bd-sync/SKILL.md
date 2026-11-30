---
name: bd-sync
description: >
  Sync beads data with Dolt remotes, bootstrap clones, and distinguish Dolt
  push/pull from the JSONL export. Use when setting up remotes, cloning,
  diagnosing stale exports, or recovering sync.
---

# Beads sync (Dolt vs JSONL)

> Conceptual guidance beside `bd prime`. For flag-level CLI detail, run
> `bd prime` or `bd dolt --help` / `bd export --help`. Full write-up:
> `docs/core-concepts/sync-concepts.md`.

The local Dolt database is the source of truth for `bd list`, `bd show`,
`bd ready`, and every write. Cross-machine sync uses Dolt remotes — not
git-merging JSONL.

## Canonical sync

```bash
bd dolt push
bd dolt pull
```

On typical git-hosted projects, `bd init` wires the git `origin` URL as the
Dolt remote. History lives under `refs/dolt/data`, separate from
`refs/heads/main`. Fresh clones should run `bd bootstrap` so they clone that
Dolt history and keep the remote configured for later push/pull.

## What JSONL is for

`.beads/issues.jsonl` is a **passive export** for viewers, interchange, and
migration. It is not durable sync and not a database backup.

- Backup: `bd backup` (not "copy the JSONL").
- Sync: `bd dolt push` / `bd dolt pull`.
- Do not use routine `bd import .beads/issues.jsonl` instead of `bd dolt pull`.
  Import is upsert-only and cannot infer deletions.

With `export.auto=true`, export refreshes after eligible mutating commands,
but `export.interval` (default `60s`) is only a minimum gap — the file can
lag until another eligible write or an explicit export
(`bd doctor --check=export` / `bd export`).

## Modes worth knowing

| Mode | Meaning |
|------|---------|
| Embedded (default `bd init`) | Data under `.beads/embeddeddolt/` |
| Server (`bd init --server`) | Data under `.beads/dolt/` + `dolt sql-server` |
| Stealth (`bd init --stealth`) | Local beads without committing integration files; pair with `dolt.local-only` if you also want no Dolt network sync |
| Contributor (`bd init --contributor`) | Route planning beads away from the shared project DB |

Never present `.beads/dolt/` as the general path for every install.

## Repair pointers

- Authoritative machine first when re-wiring remotes on older projects.
- `bd doctor` for health; prefer its named checks over ad-hoc file edits.
- Pre-commit may refresh JSONL when beads paths are staged — that still does
  **not** push Dolt history.

## Agent authority

Default agent profile is conservative: report proposed `bd dolt push` /
`git push` rather than running them unless the user or
`agent.profile=team-maintainer` (or an explicit instruction) authorizes it.
`bd prime` reflects the active profile.
