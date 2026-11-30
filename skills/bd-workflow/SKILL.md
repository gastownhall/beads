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

## Prerequisites

```bash
bd --version          # install from https://beads.gascity.com/ if missing
bd prime              # AI-optimized workflow context (source of truth for CLI)
```

Humans run `bd init` once in a project. Agents should not re-init casually.
Optional agent wiring: `bd setup claude`, `bd setup codex`, `bd setup cursor`
(see `docs/getting-started/ide-setup.md`). Prefer CLI + hooks over MCP when a
shell is available; MCP schemas cost far more context.

## Session protocol

1. `bd ready --json` — list claimable work (open, unblocked, not deferred).
2. `bd show <id> --json` — full context; add `--long` for extended metadata.
3. `bd update <id> --claim --json` — atomic assignee + `in_progress`.
4. Append notes as you work (compaction survival).
5. Discoveries mid-task: create follow-ups with
   `--deps discovered-from:<current-id>` rather than losing them.
6. `bd close <id> --reason "..."` — complete the bead.
7. If a Dolt remote is configured: `bd dolt push` (only with explicit authority).

Append `--json` to any command for structured output. Status glyphs:
`○` open `◐` in_progress `●` blocked `✓` closed `❄` deferred.

## Create and link

```bash
bd create "OAuth integration" -t epic -p 1 --json
bd create "Token storage" -t task -p 1 --deps blocks:<epic-id> --json
bd dep add <child> <parent>          # or use --deps on create
bd update <id> --append-notes "..."  # never bd edit (opens $EDITOR)
```

Priorities are `P0`–`P4` labels (not status glyphs). Types include `task`,
`bug`, `feature`, `epic`, and others listed by `bd create --help`.

## Memories and priming

- `bd remember "project fact"` — durable facts `bd prime` reinjects later.
- `bd prime` — workflow + memories; hooks often run this on session start /
  pre-compact. Do not paste large CLI manuals into chat; re-run `bd prime`
  or `bd <cmd> --help`.

## Common failures

| Symptom | Fix |
|---------|-----|
| `database not found` | `bd init <prefix>` in the project (human-driven) |
| Ready list empty but work exists | Check blockers, `in_progress`, deferred; `bd show <id>` |
| Export looks stale | JSONL is an export, not sync — see skill `bd-sync` |
| MCP-only host | Install `beads-mcp` and use tools; still prefer CLI when possible |

## What not to do

- Do not track multi-session work only in markdown TODO lists.
- Do not treat `.beads/issues.jsonl` as the database or as cross-machine sync.
- Do not invent orchestration policy (routing, retries, swarm rules) inside
  beads issues; keep beads as issue primitives (see project charter).
