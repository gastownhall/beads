---
title: Introduction
description: Track dependencies, find ready work, and pick up where the last coding session ended.
---

**Beads** (`bd`) is a self-hosted issue tracker for you and your coding agents.
It keeps track of what's ready, who's working on it and where the last session stopped.
Each issue is a **bead**.

These docs are for the [Beads 1.4.0](https://github.com/gastownhall/beads/releases/tag/v1.4.0) release.
[Back up before upgrading](/getting-started/upgrading). The new CLI can't read or export
a 1.3.x database until you agree to a one-way migration.

## Why Beads?

An open issue can still be blocked. When several agents pick work at once,
each needs to know what can start and what has to wait.

- **AI-native workflows** - [Hash IDs](/core-concepts/hash-ids) let agents create issues independently with little risk of picking the same ID.
- **Dolt-backed storage** - Dolt is a database that keeps a history of changes. You can work offline and sync with teammates later.
- **Dependency-aware execution** - If a review depends on a draft, `bd ready` shows the review only after the draft is complete.
- **Formula system** - Save the steps of a repeatable workflow, such as cutting a release, and reuse them next time.
- **Multi-agent coordination** - Agents can claim separate issues, route work to another project and wait for approval.

## Quick Start

Install once with Homebrew on macOS or Linux. See [Installation](/getting-started/installation) for npm, the install script and other options.

```bash
brew install beads
```

In a new project, `bd init` creates the database and can commit Git hooks and agent instructions.
Accept the [defaults](/getting-started/quickstart#initialize) for your own local project.
Joining an existing team? [Get the team's issues](/getting-started/sync-setup#cloning-to-a-new-computer) instead.

```bash
cd your-project
bd init
```

Create your first issue and see what's ready.

```bash
bd create "Draft the README"
bd ready
```

```text
✓ Created issue: your-project-5pf — Draft the README
  Priority: P2
  Status: open

○ your-project-5pf P2 Draft the README
```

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

Use `--json` for programmatic access. Use the ID from `bd list` in the
next commands. Here it's `your-project-5pf`.

```bash
bd list --json
bd show your-project-5pf --json

# Track discovered work during implementation
bd create "Found bug in auth" --description="Details..." \
  --deps discovered-from:your-project-5pf --json
```

If the project uses a shared remote, run `bd dolt push` at the end of the session.
If Beads asks for migration consent, stop and show the options to the operator.

See the [agent workflow](/getting-started/agents) and [Claude Code integration](/integrations/claude-code) for detailed agent instructions.

## Architecture

```
Dolt DB (.beads/embeddeddolt/ in embedded mode,
         .beads/dolt/ in server mode; gitignored)
    ↕ dolt commit
Local Dolt history
    ↕ dolt push/pull
Remote Dolt repository (shared across machines)
```

To share issues across machines, configure a [Dolt remote](/getting-started/sync-setup)
and use `bd dolt push` and `bd dolt pull`. A Git commit alone doesn't publish the database.

## Next Steps

- [Installation](/getting-started/installation) - Get bd installed
- [Quick Start](/getting-started/quickstart) - See how closing the draft makes the review ready
- [A Tour of Beads](/getting-started/tour) - Give two agents work on the same project
- [How Beads Works](/core-concepts/index) - The concept model on one page
- [CLI Reference](/cli-reference/index) - All available commands
- [Workflows](/workflows/index) - Formulas, molecules, and gates
