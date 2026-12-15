---
title: Work across agent sessions
description: Find and claim ready work, leave a useful handoff, and finish the issue in a fresh session.
---

Continue the [Quick Start](/getting-started/quickstart) with **Create API**.
In your own project, choose an issue the operator has authorized you to
work on. For editor hooks, see [Agent and IDE setup](/getting-started/ide-setup).

## Find work

In a [synced clone](/getting-started/sync-setup), pull before choosing work.
Run these commands in the project directory.

```bash
bd prime
bd ready --brief --json
```

`bd prime` prints project guidance. The JSON array lists ready work and
omits longer fields such as notes. If it's empty, run `bd ready --explain`
to see blockers. Report what's waiting if nothing is ready.

## Inspect and claim

In the Quick Start shell, `api` holds the issue ID. In a new shell, set
`api` to the full ID from the JSON result first.

```bash
bd show "$api" --json
```

Read the description, acceptance criteria and notes. To review the latest
comments in text, use `bd show "$api" --comments-tail 3`. If the issue
matches your assignment, claim it.

```bash
bd update "$api" --claim --json
```

Check the returned `assignee` and `in_progress` status before editing. If
someone else claimed it, refresh the queue. Claims are atomic within one
database. Separate offline clones can claim the same work before syncing.

## Leave a handoff

Record what you verified and the next concrete step. Append to preserve
previous notes. If you discover separate work, link it to its source.

```bash
bd update "$api" --append-notes "Database is ready. Next, test that GET /items returns an empty list." --json
bd create "Document GET /items" -t task --deps "discovered-from:$api" --json
```

`discovered-from` records where the task came from. Add a
[blocking dependency](/core-concepts/dependencies) if it must wait.
In a synced clone, push the handoff with `bd dolt push`.

## Resume and finish

Start a fresh session in the same project. Check what was in progress.

```bash
bd prime
bd show --current --json
```

Check the ID, assignee, status and notes. `--current` can return the last
issue touched. If needed, look up the original ID with `bd show <id> --json`.
Set `api` again to the verified ID. Finish the work and run the project's
checks. If the API passed the test in this example, record the outcome.

```bash
bd close "$api" --reason "GET /items returns an empty list. API tests pass." --json
bd ready --brief --json
```

If verification fails, leave the issue open and append the failure and next
step. Publish issue changes with `bd dolt push` where configured. Push code
separately with Git.

## When a migration blocks work

Stop and report the command, `bd version` and the refusal. If
`migrate_consent.human_decision_required` or
`remote_migrate_gate.human_decision_required` is true, show the operator
the corresponding `options`. Leave migration commands, force flags and
consent variables to the operator. [Upgrading](/getting-started/upgrading)
requires a backup and a decision about which database migrates first.
