---
title: Quick Start
description: Initialize beads, create issues with dependencies, find ready work, and unblock your next task
---

## Why Beads?

You need a database before you can build the API. A list of open issues
shows both. Beads records which issue depends on the other so the next
person or agent can start with `bd ready`.

## Installation

[Install the CLI](/getting-started/installation) and check `bd version`.
Already using Beads? Read [Upgrading](/getting-started/upgrading) before
replacing your binary. Joining a project with a shared database? Follow
[Sync setup](/getting-started/sync-setup) instead of initializing a new one.

## Initialize

Use a new Git repository for this exercise. Run the examples in one Bash
or Zsh session so the issue IDs stay in your shell variables.

```bash
git init beads-demo
cd beads-demo
bd init --non-interactive
```

Beads stores issues in Dolt, a database that keeps a history of changes.
It runs inside `bd`, so you don't need a server. Setup also installs Git
hooks and agent instructions and can commit these files to Git.

### Role configuration

`--non-interactive` skips prompts and defaults to the maintainer role.
For your own project, use plain `bd init` for interactive setup.
[`bd init`](/cli-reference/init) also offers `--contributor` for a separate
planning repository, `--team` for team setup, `--stealth` for private use
and `--server` for concurrent writers.

## Your first issues

```bash
db=$(bd create "Set up database" -t task -p 1 --silent)
api=$(bd create "Create API" -t feature -p 2 --silent)
bd list --status open
```

Both issues are open. `--silent` prints just the new bead's hash ID.
`$db` and `$api` now hold the IDs for this project. Lower priority numbers
mean more urgent work, with P0 the highest.

## Add dependencies

Put the waiting issue first and its blocker second.

```bash
bd dep add "$api" "$db"
bd dep tree "$api"
```

## Find ready work

```bash
bd ready
bd ready --explain
```

Only **Set up database** is ready. The explanation shows why **Create API**
is blocked. To inspect the same decision in a script, use
`bd ready --explain --json` and look at `blocked[0].blocked_by`.

## Work the queue

```bash
bd update "$db" --claim
bd show "$db"
```

The issue now has an assignee and the status `in_progress`. In this demo,
assume the database is ready. Close the issue and check again.

```bash
bd close "$db" --reason "Database is ready"
bd ready
```

Now **Create API** is ready. Open a new session in the same repository and
run `bd ready` again. The dependency and the result survive the session.

## Next steps

- [Continue with an agent](/getting-started/agents) to claim the API issue and leave notes for the next session.
- [Set up sync](/getting-started/sync-setup) to share issues. The demo has no remote.
- [Group issues under an epic](/core-concepts/issues) or [organize them with labels and metadata](/core-concepts/issues#labels-and-metadata).
- [See how Beads decides what's ready](/core-concepts/index).
