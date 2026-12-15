---
title: Introduction
description: Track dependencies, find ready work, and pick up where the last coding session ended.
---

Beads (`bd`) keeps a project's issues and dependencies in a version-controlled
Dolt database. A new agent can see what changed and what to do next without
reading the previous session's chat.

<Warning>
Upgrading to [Beads 1.4.0](https://github.com/gastownhall/beads/releases/tag/v1.4.0)?
[Back up before installing](/getting-started/upgrading). The new CLI refuses
issue reads and exports from a 1.3.x database until you agree to a one-way
migration.
</Warning>

## Quick Start

Suppose the API needs a database. Both issues are open, but only one can
start. Record the dependency once. `bd ready` shows the database work
first and the API once the database issue closes.

[Try it in a new project](/getting-started/quickstart) or
[join a team's existing project](/getting-started/sync-setup).

## Why Beads?

- **Resume work** with `bd prime` for project context and `bd ready` for the next issue.
- **Coordinate agents** with `bd update <id> --claim` to assign an issue and mark it in progress together.
- **Repeat a workflow** with a [formula](/workflows/formulas) that defines the steps and their dependencies.

## Core Concepts

The whole model on one page: [How Beads Works](/core-concepts/index).

| Concept | Description |
|---------|-------------|
| [**Beads (issues)**](/core-concepts/issues) | Work items with priorities, types, labels, and dependencies |
| [**Dependencies**](/core-concepts/dependencies) | `blocks`, `parent-child`, `discovered-from`, `related` |
| [**Sync**](/core-concepts/sync-concepts) | Dolt push/pull over your git remote — no server to run |
| [**Formulas**](/workflows/formulas) | Declarative workflow templates (TOML or JSON) |
| [**Molecules**](/workflows/molecules) | Work graphs instantiated from formulas |
| [**Gates**](/workflows/gates) | Async coordination primitives (human, timer, GitHub) |

## For AI Agents

Start with `bd ready --json`. Use an ID from that result with `bd show <id> --json`
before claiming it. If the claim fails, refresh the list. Another agent may
have claimed the issue.

If a command reports `migrate_consent.human_decision_required` or
`remote_migrate_gate.human_decision_required`, stop and show the options
to the operator. Running a suggested migration command can change the
database permanently.

See [Agent and IDE setup](/getting-started/ide-setup) and
[JSON output](/reference/json-schema).

## Architecture

The default [embedded database](/architecture/dolt) lives in
`.beads/embeddeddolt/`. To share issues across machines, configure a
[Dolt remote](/getting-started/sync-setup) and use `bd dolt push` and
`bd dolt pull`. A Git commit alone doesn't publish the database.

## Next Steps

- [Installation](/getting-started/installation) - Get bd installed
- [Quick Start](/getting-started/quickstart) - Create your first issues
- [How Beads Works](/core-concepts/index) - The concept model on one page
- [CLI Reference](/cli-reference/index) - All available commands
- [Workflows](/workflows/index) - Formulas, molecules, and gates
