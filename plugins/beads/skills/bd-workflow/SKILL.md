---
name: bd-workflow
description: >
  Use beads (bd) for durable, dependency-aware task tracking across agent
  sessions. Trigger when claiming ready work, creating beads, updating status,
  recovering after compaction, or choosing bd versus ephemeral todos.
---

# Beads workflow for agents

Beads (`bd`) is a Dolt-backed graph issue tracker. Use it when work must
survive compaction, span sessions, or depend on other work. Prefer ephemeral
todos only for single-session linear steps you will not need later.

**Decision test:** "Will I need this context in two weeks?" If yes, use `bd`.

> These skills sit beside the core `beads` skill and `bd prime`. Per
> `plugins/beads/skills/beads/adr/0001-bd-prime-as-source-of-truth.md`, do
> **not** treat this file as a CLI manual — run `bd prime` / `bd <cmd> --help`
> for command forms. This skill covers *when* and *how to think* about bd.

## Prerequisites

```bash
bd --version          # install from https://beads.gascity.com/ if missing
bd prime              # AI-optimized workflow context (CLI source of truth)
```

Humans run `bd init` once in a project. Agents should not re-init casually.
Optional agent wiring: `bd setup claude`, `bd setup codex`, `bd setup cursor`
(see `docs/getting-started/ide-setup.md`). Prefer CLI + hooks over MCP when a
shell is available.

## Session protocol

1. List claimable work (`bd ready`).
2. Read context (`bd show`); use `--long` when you need extended metadata.
3. Claim atomically (`bd update <id> --claim`).
4. Append notes as you work (compaction survival) — never `bd edit`.
5. Mid-task discoveries: create follow-ups with `discovered-from` deps.
6. Close when done; `bd dolt push` only with explicit authority.

Append `--json` for structured output. Status glyphs:
`○` open `◐` in_progress `●` blocked `✓` closed `❄` deferred.
Priorities are `P0`–`P4` labels (not status glyphs).

## Create and link

```bash
bd create "OAuth integration" -t epic -p 1 --json
# Epic waits for the task (--deps blocks:id makes id depend on this issue):
bd create "Token storage" -t task -p 1 --deps blocks:<epic-id> --json
# Same edge after create: bd dep add <epic-id> <task-id>
# or, instead of the line above — hierarchy (child under epic), not a blocks edge:
bd create "Token storage" -t task -p 1 --parent <epic-id> --json
bd update <id> --append-notes "..."
```

## Memories and priming

- `bd remember "project fact"` — durable facts `bd prime` reinjects later.
- Hooks often run `bd prime` on session start / pre-compact. Re-run it
  instead of pasting CLI manuals into chat.

## Common failures

| Symptom | Fix |
|---------|-----|
| `no beads database found` | `bd init --prefix <prefix>` in the project (human-driven) |
| Ready list empty but work exists | Check blockers, `in_progress`, deferred; `bd show <id>` |
| Export looks stale | JSONL is an export, not sync — see skill `bd-sync` |
| MCP-only host | Prefer CLI when possible; MCP is a last resort |

## What not to do

- Do not track multi-session work only in markdown TODO lists.
- Do not treat `.beads/issues.jsonl` as the database or as cross-machine sync.
- Do not invent orchestration policy (routing, retries, swarm rules) inside
  beads issues; keep beads as issue primitives (see project charter).
