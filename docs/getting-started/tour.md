---
title: A Tour of Beads
description: Direct a README review, then let two independent agents choose work and hand the result back to you.
---

You'll make a one-page guide to taking a five-minute walk. First you'll
assign a review to one agent. Then two agents will pick their own tasks.
When both finish, Beads will show you that the guide is ready to assemble.

The examples use Claude Code. Any coding agent that can run `bd` in
your project can follow the prompts. To try it yourself, use the terminal
alternatives below. You'll need [Beads](/getting-started/installation),
Git and a Bash or Zsh shell.

## Start with a draft

If you just finished the [Quick Start](/getting-started/quickstart),
stay in `beads-demo`. Run `bd ready` and check that **Review the README**
is the only ready task. If you already did the review or have other work
in this project, use a fresh demo instead.

<Accordion title="Starting here? Create the demo in an empty directory">
Run these commands in one shell. Beads installs Git hooks and can commit
setup files, so use a new repository. “No Dolt remote configured” is
expected for a local demo.

```bash
git init walk-demo
cd walk-demo
bd init --non-interactive
draft=$(bd create "Draft the README" --silent)
review=$(bd create "Review the README" --silent)
bd dep add "$review" "$draft"
bd close "$draft" --reason "Draft ready for review"
bd ready
```
</Accordion>

The Quick Start used an imaginary draft. Give the reviewer a real one.
Run this only in the demo, where there's no `README.md` yet.

```bash
printf '# Five-minute walk\n\nTake a short walk on your next break.\n' > README.md
```

## Assign the review

Start `claude` in the demo directory. Give it this assignment.

> Find the ready issue titled "Review the README" with `bd ready`.
> Claim it with `bd update <id> --claim` using its actual ID. Read README.md.
> Can a reader tell when to turn back or what to do if it rains?
> Append your findings to the issue with `bd update <id> --append-notes`.
> Close the review with a reason and report the ID. Leave the files alone.
> Stop if the claim fails.

<Accordion title="Review it yourself in the terminal">
If you opened a new shell, set `review` to the ID shown by `bd ready`.
For example, if the ID is `walk-demo-abc`, run `review=walk-demo-abc`.

```bash
bd update "$review" --claim
cat README.md
bd update "$review" --append-notes "Missing a turnaround time and a rainy-day option."
bd close "$review" --reason "Recorded two gaps in the draft"
```
</Accordion>

If you used an agent, exit the chat. In your shell, run `bd show <id>`
with the review ID. Check for the two missing details and a closed status.

## Split the work

An [epic](/core-concepts/issues#hierarchical-issues) groups related issues.
Use `-t epic` to create one, then `--parent` to put three tasks under it.
Set their priorities with `-p`. Lower numbers come first.
Run the rest of the Bash examples in the same shell to keep the IDs.

```bash
epic=$(bd create "Finish the walking guide" -t epic --silent)
route=$(bd create "Write the turnaround time in route.md" --parent "$epic" -p 1 --silent)
rain=$(bd create "Write a rainy-day option in rain.md" --parent "$epic" -p 1 --silent)
assemble=$(bd create "Assemble the README" --parent "$epic" -p 2 --silent)
bd dep add "$assemble" "$route"
bd dep add "$assemble" "$rain"
bd ready --type task
bd blocked
```

Both writing tasks should be ready. Priorities suggest an order.
[Dependencies](/core-concepts/dependencies) make assembly wait for both
tasks to close. `bd blocked` shows both blockers. The `--type task`
filter keeps the epic out of the agents' choices.

## Let two agents choose

Open two more terminals in the **same demo directory**. Keep the original
shell for checking progress. Give each session a different name so you can
tell who claimed what, even though both use your Git account.

| Terminal | Start Claude Code |
| --- | --- |
| First | `BEADS_ACTOR=blue claude` |
| Second | `BEADS_ACTOR=green claude` |

Send the **same prompt** to each session.

> Run `bd ready --type task --claim --json` once. It picks and claims one
> task. Report the ID, title and assignee. If you got no task, stop.
> Write only the file named by your task. For route.md, give the turnaround
> time for a five-minute out-and-back walk. For rain.md, suggest an indoor
> alternative. Write one sentence. Leave the issue open and wait for me.

<Accordion title="Try both roles yourself in the terminal">
Run each command once. Read the returned titles to see which actor got
which task. Either order is fine.

```bash
bd --actor blue ready --type task --claim --json
bd --actor green ready --type task --claim --json
printf 'Turn back after two and a half minutes.\n' > route.md
printf 'If it rains, walk indoors for five minutes.\n' > rain.md
```
</Accordion>

In the original shell, inspect the assignments and the two files.

```bash
bd show "$route" "$rain"
cat route.md rain.md
bd ready --type task
```

Look for two different assignees, both `in_progress`. No task is ready.
The agents claimed the writing tasks and assembly is still blocked.
Beads coordinates the claims. Separate files let both agents write safely.

## Finish the handoff

Ask just the first agent to finish.

> Close only the issue you claimed with `bd close <id> --reason "Wrote the requested section"`.
> Tell me which file you wrote and stop.

In the original shell, run `bd blocked`. Assembly now has one blocker.
Send the same instruction to the second agent.

<Accordion title="Close both tasks yourself in the terminal">
Use the assignee shown by `bd show` for each task. Swap the actor names
below if green claimed the route.

```bash
bd --actor blue close "$route" --reason "Added the turnaround time"
bd blocked
bd --actor green close "$rain" --reason "Added an indoor option"
```
</Accordion>

Run `bd ready --type task`. Only **Assemble the README** should appear.
Claim it, add the two sentences once and read the result.

```bash
bd update "$assemble" --claim
cat route.md rain.md >> README.md
cat README.md
```

If the guide answers both review questions, close the task and its epic.

```bash
bd close "$assemble" --reason "Verified both suggestions in the README"
bd close "$epic" --reason "Walking guide complete"
bd ready
```

The demo queue is empty. The guide is in `README.md`. You can inspect
the work behind it with `bd show "$epic"`.

## Working across clones

These sessions shared one local database. People working in separate
clones exchange Beads history by pushing and pulling through a Dolt
remote, which can use the same Git repository as your code. They see
each other's changes after syncing. Follow [Sync Setup](/getting-started/sync-setup)
to try that workflow.
