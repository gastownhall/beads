---
title: Work across agent sessions
description: Find and claim ready work, leave a useful handoff, and finish the issue in a fresh session.
---

Use this exercise after the [Quick Start](/getting-started/quickstart)
while **Review the README** is still ready. To practice assigning the
review and running two agents together, [take the tour](/getting-started/tour)
instead.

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

In the Quick Start shell, `review` holds the review issue ID. In a fresh
shell, set `review` to the full ID from the JSON result first.

```bash
bd show "$review" --json
```

Read the description, acceptance criteria and notes. To review the latest
comments in text, use `bd show "$review" --comments-tail 3`. If the issue
matches your assignment, claim it.

```bash
bd update "$review" --claim --json
```

Check the returned `assignee` and `in_progress` status before editing. If
someone else claimed it, refresh the queue. Claims are atomic within one
database. Separate offline clones can claim the same work before syncing.

## Leave a handoff

Record what you verified and the next concrete step. Append to preserve
previous notes. If you discover separate work, link it to its source.

```bash
bd update "$review" --append-notes "Next, check whether the opening paragraph explains who the project is for." --json
bd create "Add a usage example to the README" --deps "discovered-from:$review" --json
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
Set `review` again to the verified ID. For this exercise, imagine you've
finished the review. In a real project, verify the work before closing.

```bash
bd close "$review" --reason "Reviewed the introduction and filed a follow-up for a usage example." --json
bd ready --brief --json
```

Look for **Add a usage example to the README** in the ready list.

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
