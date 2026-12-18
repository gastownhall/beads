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

In a [synced clone](/getting-started/sync-setup), run `bd dolt pull` before choosing work.
Run these commands in the project directory.

```bash
bd prime
bd ready
```

`bd prime` prints project guidance. Here's the ready issue from the
Quick Start. Output is abbreviated. **Use your own IDs** in each command.

```text
○ beads-demo-998 P2 Review the README
```

An agent can use `bd ready --brief --json` for a shorter list of fields.
If the queue is empty, run `bd ready --explain` to see blockers.

## Inspect and claim

Use the ID from the queue to check the assignment.

```bash
bd show beads-demo-998
```

```text
○ beads-demo-998 · Review the README   [P2 · OPEN]
```

Read the description, acceptance criteria and notes. If the issue matches
your assignment, claim it and check the result.

```bash
bd update beads-demo-998 --claim
bd show beads-demo-998
```

```text
✓ Updated issue: beads-demo-998 — Review the README
◐ beads-demo-998 · Review the README   [P2 · IN_PROGRESS]
Created by: reader · Assignee: reader · Type: task
```

Check that you're the assignee before editing. If someone else claimed
the issue, refresh the queue. Claims are atomic within one database.
Separate offline clones can claim the same work before syncing.

## Leave a handoff

Append the next step to the review. If you spot separate work, link it
to the review with `discovered-from`.

```bash
bd update beads-demo-998 --append-notes "Next, check whether the opening paragraph explains who the project is for."
bd create "Add a usage example to the README" --deps discovered-from:beads-demo-998
```

```text
✓ Updated issue: beads-demo-998 — Review the README
✓ Created issue: beads-demo-3wj — Add a usage example to the README
```

The new issue has its own ID, `beads-demo-3wj`. It can start immediately.
Add a [blocking dependency](/core-concepts/dependencies) if it must wait.
In a synced clone, push the handoff with `bd dolt push`.

## Resume and finish

Start a fresh session in the same project with the same actor name.
If you switched clones, run `bd dolt pull` first. Check what was in progress.

```bash
bd prime
bd show --current
```

```text
◐ beads-demo-998 · Review the README   [P2 · IN_PROGRESS]
Created by: reader · Assignee: reader · Type: task

NOTES
  Next, check whether the opening paragraph explains who the project is for.
```

Check the ID and assignee. If `--current` shows a different issue or none, use
the original review ID with `bd show beads-demo-998`. For this exercise,
imagine you've finished the review. In a real project, verify the work first.

```bash
bd close beads-demo-998
bd ready
```

```text
✓ Closed beads-demo-998 — Review the README: Closed
○ beads-demo-3wj P2 Add a usage example to the README
```

The remaining issue has the ID from the handoff. For automation, add
`--json` to `bd ready`, `bd show` and `bd update` to check IDs, status
and assignees programmatically.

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
