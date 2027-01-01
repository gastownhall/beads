---
title: Introduction
description: Dependency-aware, Dolt-backed issue tracker built for AI coding agents that survive context loss
---

> <img src="/images/favicon.png" alt="" width="56" height="56" noZoom />
>
> Beads is managed by Gas City, Inc. along with an amazing community. If you're interested in a hosted version of Beads to share with your team, check out [Beads Cloud](https://gascity.com).

**Beads** (`bd`) is a Dolt-powered issue tracker designed for AI-supervised coding workflows.

These docs are for the [Beads 1.5.1](https://github.com/gastownhall/beads/releases/tag/v1.5.1) release. [Back up before upgrading](/getting-started/upgrading). The migration is one-way, and 1.5.1 refuses a database from 1.4.x or earlier until you consent with `bd migrate schema`. The migration also recomputes the `is_blocked` flags that migration 0059 left wrong on older Dolt engines.

## Why Beads?

Traditional issue trackers (Jira, GitHub Issues) weren't designed for AI agents. Beads was built from the ground up for:

- **AI-native workflows** - Hash-based IDs reduce the risk of collisions when multiple agents work concurrently
- **Dolt-backed storage** - Issues stored in a version-controlled SQL database, enabling collaboration via Dolt-native replication
- **Dependency-aware execution** - `bd ready` shows only unblocked work
- **Formula system** - Declarative templates for repeatable workflows
- **Multi-agent coordination** - Routing, gates, and molecules for complex workflows

## Quick Start

Choose one [installation method](/getting-started/installation).

```bash
# Install via Homebrew (macOS/Linux)
brew install beads
```

```bash
# Or quick install (macOS/Linux/FreeBSD)
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

`bd init` can commit hooks and agent instructions. For an existing team database, [bootstrap the clone](/getting-started/sync-setup#cloning-to-a-new-computer) instead.

```bash
# Initialize in your project
cd your-project
bd init

# Create your first issue
bd create "Draft the README"

# See ready work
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

Beads is optimized for AI coding agents:

```bash
# Always use --json for programmatic access
bd list --json
bd show your-project-5pf --json

# Track discovered work during implementation
bd create "Found bug in auth" --description="Details..." \
  --deps discovered-from:your-project-5pf --json

# Push changes at end of session if you have a shared Dolt remote
bd dolt push
```

If a migration requires consent, stop and ask the operator. See the [agent workflow](/getting-started/agents) and the [Claude Code integration](/integrations/claude-code) for detailed agent instructions.

## Architecture

```
Dolt DB (.beads/embeddeddolt/ in embedded mode,
         .beads/dolt/ in server mode; gitignored)
    ↕ dolt commit
Local Dolt history
    ↕ dolt push/pull
Remote Dolt repository (shared across machines)
```

Teammates in other clones see your changes after you run `bd dolt push` and they run `bd dolt pull`. See [Sync Setup](/getting-started/sync-setup).

## Next Steps

- [Installation](/getting-started/installation) - Get bd installed
- [Quick Start](/getting-started/quickstart) - Create your first issues
- [A Tour of Beads](/getting-started/tour) - Work with two coding agents
- [How Beads Works](/core-concepts/index) - The concept model on one page
- [CLI Reference](/cli-reference/index) - All available commands
- [Workflows](/workflows/index) - Formulas, molecules, and gates
