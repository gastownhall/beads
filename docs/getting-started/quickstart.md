---
title: Quick Start
description: Initialize beads, create issues with dependencies, find ready work, and sync with your team in a few minutes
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

This creates an embedded Dolt database in `.beads/embeddeddolt/`,
installs Git hooks, and sets up agent instructions. You don't need a
separate database server.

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

## Track progress

| Question | Command |
| --- | --- |
| What's still blocked? | `bd blocked` |
| How much work is left? | `bd stats` |
| What changed in a long discussion? | `bd show <id> --comments-tail 3` |

## Hierarchical issues (epics)

Group related work under an epic with `bd create "Design login UI" --parent <epic-id>`.
Use a blocking dependency when one issue must wait for another.
See [Issues & Dependencies](/core-concepts/issues).

## Team sync

Use `bd dolt remote list` to check for a remote. The demo repository has
none. [Set up sync](/getting-started/sync-setup) before using `bd dolt push`
to publish issues and `bd dolt pull` to get teammates' changes. On a Git
remote, Beads keeps the database under `refs/dolt/data`, separate from code.

## Optional: Notion sync

<Accordion title="Connect a Notion database">
If you keep project issues in Notion, supply an integration token first.

```bash
export NOTION_TOKEN=<your-token>
# or, if .beads/config.yaml is not tracked by git:
bd config set notion.token <your-token>
```

`bd config set` never writes the token to the Dolt database, so `bd dolt push` does not send it to a remote. It writes the token to `.beads/config.yaml` instead, and refuses when that file is tracked by git, as it is after `bd init` in a git repository.

Then either create a new Beads database under a parent page or connect to an existing target:

```bash
bd notion init --parent <page-id>
# or
bd notion connect --url <notion-database-or-data-source-url>
```

Directly setting `notion.data_source_id` remains available as an escape hatch for advanced setups.

Check which auth source is active and whether the target schema is ready:

```bash
bd notion status
bd notion status --json
```

Preview or run sync:

```bash
bd notion sync --dry-run
bd notion sync
bd notion sync --pull
bd notion sync --push
```

</Accordion>

## Database location

By default (embedded mode), data is stored in `.beads/embeddeddolt/` within your repository.
In server mode, data is managed by the external `dolt sql-server`.

## Migrating databases

Read [Upgrading](/getting-started/upgrading) **before** installing a new
version over an existing one. If an agent sees a migration refusal, it
should stop and report it. Running `bd migrate schema` grants consent
without a prompt.

## Database maintenance

Inspect completed work with `bd list --status closed`. Review
[maintenance and backup options](/architecture/dolt) before removing data.

## Next steps

- [Set up your coding agent](/getting-started/ide-setup)
- [Rename labels, count issues by metadata and read comments](/core-concepts/issues#labels-and-metadata)
- [Learn how Beads decides what's ready](/core-concepts/index)
- [Browse the CLI reference](/cli-reference/index)
