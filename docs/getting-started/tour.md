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
Use a fresh Git repository. Beads can commit setup files. Run `bd init`
and press **Enter** to accept the defaults for contributor mode and
auto-export. “No Dolt remote configured” is expected for a local demo.

```bash
git init beads-demo
cd beads-demo
bd init
```

You only need the review issue to start the tour.

```bash
bd create "Review the README"
```

```text
✓ Created issue: beads-demo-998 — Review the README
```
</Accordion>

In the examples, `beads-demo-998` is the review ID. **Use the IDs your
commands print** wherever you see the example IDs. Output is abbreviated.

Give the reviewer a real draft.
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
Use the review ID from `bd ready`.

```bash
bd update beads-demo-998 --claim
cat README.md
```

```text
✓ Updated issue: beads-demo-998 — Review the README
# Five-minute walk

Take a short walk on your next break.
```

Record the gaps and close the review.

```bash
bd update beads-demo-998 --append-notes "Missing a turnaround time and a rainy-day option."
bd close beads-demo-998 --reason "Recorded two gaps in the draft"
```

```text
✓ Updated issue: beads-demo-998 — Review the README
✓ Closed beads-demo-998 — Review the README: Recorded two gaps in the draft
```
</Accordion>

If you used an agent, exit the chat and run `bd show beads-demo-998`
with the ID it reported. Check for the two missing details and a closed status.

## Split the work

An [epic](/core-concepts/issues#hierarchical-issues) groups related issues.
Create one for the walking guide.

```bash
bd create "Finish the walking guide" -t epic
```

```text
✓ Created issue: beads-demo-te5 — Finish the walking guide
```

Pass the epic ID to `--parent` for each task.

```bash
bd create "Write the turnaround time in route.md" --parent beads-demo-te5
bd create "Write a rainy-day option in rain.md" --parent beads-demo-te5
bd create "Assemble the README" --parent beads-demo-te5
```

```text
✓ Created issue: beads-demo-te5.1 — Write the turnaround time in route.md
✓ Created issue: beads-demo-te5.2 — Write a rainy-day option in rain.md
✓ Created issue: beads-demo-te5.3 — Assemble the README
```

The suffixes show which tasks belong to this epic. To make assembly
(`.3`) wait for both writing tasks (`.1` and `.2`), add two
[dependencies](/core-concepts/dependencies).

```bash
bd dep beads-demo-te5.1 --blocks beads-demo-te5.3
bd dep beads-demo-te5.2 --blocks beads-demo-te5.3
bd blocked
```

```text
[P2] beads-demo-te5.3: Assemble the README
  Blocked by 2 open dependencies: [beads-demo-te5.1 beads-demo-te5.2]
```

The two blockers can appear in either order. Filter by `--type task`
to leave the epic out of the list of ready work.

```bash
bd ready --type task
```

```text
○ beads-demo-te5.1 P2 Write the turnaround time in route.md ← Finish the walking guide
○ beads-demo-te5.2 P2 Write a rainy-day option in rain.md ← Finish the walking guide
```

## Let two agents choose

Start `claude` in two more terminals in the **same demo directory**.
Keep your original terminal for checking progress. Give each agent a
different name so you can tell who claimed what.

Send this prompt to the first agent. For the second, change `blue` to
`green`. Each agent asks Beads to choose and claim one ready task.

> Run `bd --actor blue ready --type task --claim` once. Report the ID
> and title. If you got no task, stop.
> Write only the file named by your task. For route.md, give the turnaround
> time for a five-minute out-and-back walk. For rain.md, suggest an indoor
> alternative. Write one sentence. Leave the issue open and wait for me.

<Accordion title="Try both roles yourself in the terminal">
Run each command once. Read the returned titles to see which actor got
which task. Either order is fine.

```bash
bd --actor blue ready --type task --claim
bd --actor green ready --type task --claim
```

```text
✓ Claimed issue: beads-demo-te5.1 — Write the turnaround time in route.md
✓ Claimed issue: beads-demo-te5.2 — Write a rainy-day option in rain.md
```

Write a sentence for each task.

```bash
printf 'Turn back after two and a half minutes.\n' > route.md
printf 'If it rains, walk indoors for five minutes.\n' > rain.md
```
</Accordion>

In the original terminal, use the two claimed IDs to check the assignments.

```bash
bd show beads-demo-te5.1 beads-demo-te5.2
```

```text
◐ beads-demo-te5.1 · Write the turnaround time in route.md   [P2 · IN_PROGRESS]
Created by: reader · Assignee: blue · Type: task

◐ beads-demo-te5.2 · Write a rainy-day option in rain.md   [P2 · IN_PROGRESS]
Created by: reader · Assignee: green · Type: task
```

Check the two sentences with `cat route.md rain.md`. Beads coordinates
the claims. Separate files let both agents write safely.

## Finish the handoff

Ask just the first agent to finish.

> Close only the issue you claimed. Use the same `--actor` name and the
> ID you reported. Tell me which file you wrote and stop.

<Accordion title="Close the first task yourself in the terminal">
Match the names to the assignees from `bd show`. Close the first task now.

```bash
bd --actor blue close beads-demo-te5.1
```
</Accordion>

Check the remaining blocker in your original terminal.

```bash
bd blocked
```

If blue finished the route, only the rainy-day task still blocks assembly.

```text
[P2] beads-demo-te5.3: Assemble the README
  Blocked by 1 open dependencies: [beads-demo-te5.2]
```

Ask the second agent to finish. If you're playing both roles, use
the ID assigned to green. In this example green wrote `rain.md`.

```bash
bd --actor green close beads-demo-te5.2
```

Check which task you can take now.

```bash
bd ready --type task
```

```text
○ beads-demo-te5.3 P2 Assemble the README ← Finish the walking guide
```

Claim that ID, append the two sentences once and read the result.

```bash
bd update beads-demo-te5.3 --claim
cat route.md rain.md >> README.md
cat README.md
```

```text
✓ Updated issue: beads-demo-te5.3 — Assemble the README
# Five-minute walk

Take a short walk on your next break.
Turn back after two and a half minutes.
If it rains, walk indoors for five minutes.
```

Your agents may have used different words. If the guide answers both
review questions, close the assembly task and then its parent epic.

```bash
bd close beads-demo-te5.3
bd close beads-demo-te5
bd ready
```

```text
✓ Closed beads-demo-te5.3 — Assemble the README: Closed
✓ Closed beads-demo-te5 — Finish the walking guide: Closed
✨ No open issues
```

## Working across clones

These sessions shared one local database. People working in separate
clones exchange Beads history by pushing and pulling through a Dolt
remote, which can use the same Git repository as your code. They see
each other's changes after syncing. Follow [Sync Setup](/getting-started/sync-setup)
to try that workflow.

For a longer-running project, check `bd stats` to see how many issues
have accumulated. [Review maintenance options](/architecture/dolt#maintenance-%E2%80%94-bd-prune-and-bd-purge)
before deleting closed issues. This demo needs no cleanup.
