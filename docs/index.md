---
title: Introduction
description: Track dependencies, find ready work, and pick up where the last coding session ended.
---

When you work with several coding agents, each needs to know what's
ready, who's already working on it and where the last session stopped.
Beads (`bd`) is a self-hosted issue tracker that keeps those answers in
your project. Each issue is a **bead**. Link two beads to record which
one has to finish first.

These docs are for the [Beads 1.4.0 release](https://github.com/gastownhall/beads/releases/tag/v1.4.0).
The [CLI reference](/cli-reference/index) comes from the same release.

<Warning>
Upgrading to [Beads 1.4.0](https://github.com/gastownhall/beads/releases/tag/v1.4.0)?
[Back up before installing](/getting-started/upgrading). The new CLI refuses
issue reads and exports from a 1.3.x database until you agree to a one-way
migration.
</Warning>

## Where to start

- **Trying Beads?** Bring a terminal and Git. The [Quick Start](/getting-started/quickstart)
  shows why only one of two open issues is ready.
- **Directing agents?** [Take the tour](/getting-started/tour). Assign a
  review, then let two agents choose separate tasks in the same project.
- **Joining a project?** [Get your team's issues](/getting-started/sync-setup#cloning-to-a-new-computer)
  after cloning the code.
- **Resuming work?** [Follow one issue across sessions](/getting-started/agents)
  or [connect your editor](/getting-started/ide-setup).

## Why Beads?

- **Which issue is ready?** A README review needs a draft. `bd ready` shows
  **Draft the README** first. Close it and **Review the README** appears.
- **Who's working on it?** `bd update <id> --claim` assigns the issue
  and marks it in progress in one step.
- **Where did we stop?** Append a note to the issue. In a new session,
  use the same actor name with `bd show --current` to find your work.

## Core Concepts

[How Beads Works](/core-concepts/index) explains how issues fit together.

| Concept | Description |
|---------|-------------|
| [**Beads (issues)**](/core-concepts/issues) | Work items with priorities, types, labels, and dependencies |
| [**Dependencies**](/core-concepts/dependencies) | `blocks`, `parent-child`, `discovered-from`, `related` |
| [**Sync**](/core-concepts/sync-concepts) | Exchange issue history between clones through a Git remote |
| [**Formulas**](/workflows/formulas) | Save the steps of a recurring task as a template |
| [**Molecules**](/workflows/molecules) | Turn a template into a set of linked issues for one run |
| [**Gates**](/workflows/gates) | Wait for approval, a timer or a GitHub event before continuing |

## For AI Agents

Follow [one issue across agent sessions](/getting-started/agents).
In a synced clone, run `bd dolt pull` first. Check `bd ready --json`. Use an ID from that result with `bd show <id> --json`
before claiming it. If the claim fails, refresh the list. Another agent may
have claimed the issue.

If a command reports `migrate_consent.human_decision_required` or
`remote_migrate_gate.human_decision_required`, stop and show the options
to the operator. Running a suggested migration command can change the
database permanently.

See [Agent and IDE setup](/getting-started/ide-setup) and
[JSON output](/reference/json-schema).

## Architecture

Beads uses [Dolt](/architecture/dolt), a database that records changes like Git.
The default embedded database lives in
`.beads/embeddeddolt/`. To share issues across machines, configure a
[Dolt remote](/getting-started/sync-setup) and use `bd dolt push` and
`bd dolt pull`. A Git commit alone doesn't publish the database.

## Next Steps

- [Installation](/getting-started/installation) - Get bd installed
- [Quick Start](/getting-started/quickstart) - Create your first issues
- [How Beads Works](/core-concepts/index) - The concept model on one page
- [CLI Reference](/cli-reference/index) - All available commands
- [Workflows](/workflows/index) - Formulas, molecules, and gates
