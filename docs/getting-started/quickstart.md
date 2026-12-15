---
title: Quick Start
description: Use two example tasks to see what you can start now and what has to wait.
---

You can draft a README right away. You can only review it once there's
a draft. In this exercise you'll track both tasks in Beads. You don't
need to write a file.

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

`--non-interactive` skips setup prompts. For other options, see
[`bd init`](/cli-reference/init).

## Your first issues

```bash
draft=$(bd create "Draft the README" --silent)
review=$(bd create "Review the README" --silent)
bd list --status open
```

Both issues are open. `--silent` prints just the new issue ID, so
`$draft` and `$review` hold the IDs you'll use next.

## Add dependencies

Put the waiting issue first and its blocker second.

```bash
bd dep add "$review" "$draft"
```

## Find ready work

```bash
bd ready
bd ready --explain
```

Only **Draft the README** is ready. The explanation shows that
**Review the README** is waiting for the draft.

## Finish the draft

```bash
bd update "$draft" --claim
bd show "$draft"
```

The issue now has an assignee and the status `in_progress`. Imagine
you've finished the draft. Close its issue and check again.

```bash
bd close "$draft" --reason "Draft ready for review"
bd ready
```

Now `bd ready` shows **Review the README**. Open a new session in the same
repository and run `bd ready` again. You'll see the same review issue.

## Next steps

- [Continue with an agent](/getting-started/agents) to claim the review and leave notes for the next session.
- [Set up sync](/getting-started/sync-setup) to share issues. The demo has no remote.
- [Group issues under an epic](/core-concepts/issues) or [organize them with labels and metadata](/core-concepts/issues#labels-and-metadata).
- [See how Beads decides what's ready](/core-concepts/index).
