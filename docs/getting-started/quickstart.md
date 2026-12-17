---
title: Quick Start
description: Use two example tasks to see what you can start now and what has to wait.
---

You can draft a README right away. You can only review it once there's
a draft. In this exercise you'll track both tasks in Beads. You don't
need to write a file.

## Installation

Already using Beads? Read [Upgrading](/getting-started/upgrading) before
replacing your binary. Joining a project with a shared database? Follow
[Sync setup](/getting-started/sync-setup) instead of initializing a new one.

For a first install, choose one method from [Installation](/getting-started/installation).
For example, with Homebrew on macOS or Linux, run `brew install beads`.
With npm, run `npm install -g @beads/bd`. Check your version.

```bash
bd version
```

```text
bd version 1.4.0 (98652e20e: HEAD@98652e20e06d)
```

## Initialize

Use a new Git repository. Beads installs Git hooks and agent instructions
and can commit these files.

```bash
git init beads-demo
cd beads-demo
bd init
```

Press **Enter** at each prompt to accept the default, **No**. This is
your own demo, and you don't need a separate export of your issues.

```text
Contributing to someone else's repo? [y/N]:
Enable auto-export? [y/N]:
```

Look for these lines near the end of the output.

```text
✓ bd initialized successfully!

  Backend: dolt
  Mode: embedded
  Database: beads_demo
  Issue prefix: beads-demo
```

Dolt is a database that keeps a history of changes. It runs inside `bd`.
“No Dolt remote configured” means your work stays on this computer.

## Your first issues

Create the draft first. The examples show the relevant lines of output.

```bash
bd create "Draft the README"
```

```text
✓ Created issue: beads-demo-331 — Draft the README
  Priority: P2
  Status: open
```

`beads-demo-331` is the draft's ID. **Your IDs will differ.** Copy the
ID you see and use it wherever this example shows `beads-demo-331`.

Now create the review and take note of its ID too.

```bash
bd create "Review the README"
```

```text
✓ Created issue: beads-demo-998 — Review the README
  Priority: P2
  Status: open
```

## Add dependencies

Both issues are open. The draft has to come first, so put the draft's ID
before `--blocks` and the review's ID after it.

```bash
bd dep beads-demo-331 --blocks beads-demo-998
```

```text
✓ Added dependency: beads-demo-331 (Draft the README) blocks beads-demo-998 (Review the README)
```

## Find ready work

```bash
bd ready
```

```text
○ beads-demo-331 P2 Draft the README
```

Only the draft is ready. To see why the review is missing, run `bd ready --explain`.

## Finish the draft

Claim the ID from `bd ready`. This assigns the draft to you and marks it
in progress.

```bash
bd update beads-demo-331 --claim
```

```text
✓ Updated issue: beads-demo-331 — Draft the README
```

Imagine you've finished the draft. Close it and check the queue again.

```bash
bd close beads-demo-331
bd ready
```

```text
✓ Closed beads-demo-331 — Draft the README: Closed
○ beads-demo-998 P2 Review the README
```

The review ID you saw earlier is now ready. Open a fresh terminal in
`beads-demo` and run `bd ready` again. You'll see the same review.

## Next steps

- [Take the tour](/getting-started/tour) to turn the imaginary draft into a real README with two agents or try both roles yourself.
- [Practice a handoff](/getting-started/agents) to claim the review and leave notes for the next session instead.
- [Set up sync](/getting-started/sync-setup) to share issues. The demo has no remote.
- [Group issues under an epic](/core-concepts/issues) or [organize them with labels and metadata](/core-concepts/issues#labels-and-metadata).
- [See how Beads decides what's ready](/core-concepts/index).
