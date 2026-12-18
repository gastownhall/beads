---
title: Sync Setup
description: Share issues with teammates or pick up your work on a second computer.
---

Agents in [one working directory](/getting-started/tour) share a local
database. Teammates in separate clones each have their own copy.
They see your changes after you run `bd dolt push` and they run
`bd dolt pull`. Until then, two people can claim the same issue.

Dolt, the database inside Beads, can store issue history on the same
Git remote as your code. Code travels on branches and issue history
travels under `refs/dolt/data`.

- **Joining a team?** Start with [Cloning to a new computer](#cloning-to-a-new-computer).
- **Publishing an existing database?** [Check for a remote](#existing-projects-without-a-dolt-remote).
- **Creating the team's first database?** Follow the setup below.

## Prerequisites

Check `bd version` on each machine. If the versions differ, read
[Upgrading](/getting-started/upgrading) before changing either one.
The default embedded mode includes Dolt. In server mode, check that
the [Dolt CLI and server](/architecture/dolt#which-dolt-version-to-install)
are both 2.6.0 or newer. Proxied workspaces require direct server access
for pushes and pulls.

## Initial Setup (First Computer)

### 1. Initialize beads

If your Git remote `origin` already
has Beads history, [bootstrap a fresh clone](#cloning-to-a-new-computer).
For a new database, `bd init` can install hooks and commit project files.

```bash
cd your-project
bd init
```

For your own project, accept the [default answers](/getting-started/quickstart#initialize).
Beads creates a local database and normally configures `origin` for Dolt.
Share the setup commit through your usual Git workflow so the second
clone gets the project configuration.

### 2. Create some issues

If you already have an issue to check on the second computer, use it.
Otherwise create one and note its ID.

```bash
bd create "Draft the README"
```

```text
✓ Created issue: repo-67o — Draft the README
  Priority: P2
  Status: open
```

### 3. Verify or add a Dolt remote

Check where Beads will publish your issues.

```bash
bd dolt remote list
```

For a project hosted on GitHub, the result can look like this.

```text
origin               git+https://github.com/org/repo.git
```

Confirm that the URL points to the intended repository. If you see
`No remotes configured.`, [add a remote](#existing-projects-without-a-dolt-remote)
before continuing.

### 4. Push your issues

This publishes the database history to everyone with access to the remote.

```bash
bd dolt push
```

```text
Pushing to Dolt remote...
Push complete.
```

Check that Git now has the Beads history.

```bash
git ls-remote origin refs/dolt/data
```

```text
1d0fd20f3ebd0af2e165e8b843e766563c74d7db  refs/dolt/data
```

Your hash will differ. Look for `refs/dolt/data` after it.

## Existing Projects Without a Dolt Remote

On the machine with the authoritative database, run `bd dolt remote list`.
If the list is empty, first check whether your intended Git remote already
has Beads history with `git ls-remote origin refs/dolt/data`. If it returns
a ref, [check the existing history](/recovery/init-safety#init-adoption-refused)
before publishing. If it fails, resolve the connection error first.

For a Git remote with no Beads data, replace `org/repo` with your repository.
Use one URL, either SSH as shown or `git+https://github.com/org/repo.git`.

```bash
bd dolt remote add origin git+ssh://git@github.com/org/repo.git
bd dolt remote list
```

Adding `origin` writes `sync.remote` to `.beads/config.yaml`. Verify the
URL before [pushing your issues](#4-push-your-issues). Make sure
the change reaches teammates through Git. A fresh clone uses `bd bootstrap`.
An existing copy of the same database uses `bd dolt pull`.

`sync.remote` and `sync.git-remote` must be remote URLs. bd refuses a value
that begins with `-`, and an `ssh://` URL whose user name or host begins with
`-`, before passing it to git, Dolt or ssh, so no part of it can be parsed as
a command-line option.

## Cloning to a New Computer

When you clone a repo that already has beads data on the remote, a standard `git clone` does **not** fetch `refs/dolt/data`. You need to bootstrap the Dolt database.

### Quick path: bd bootstrap

In a fresh Git clone, preview the source before creating a database.

```bash
bd bootstrap --dry-run
```

```text
Bootstrap plan: clone from remote
  Remote: https://github.com/org/repo.git
  Database: repo
```

Check the URL and database name. If you expected shared history and
the plan proposes a fresh database, JSONL import or backup restore,
stop and check access to the remote.

Confirm the plan at the `Proceed?` prompt only if it still matches.
Then check the remote and issue list.

```bash
bd bootstrap
bd dolt remote list
bd list
```

```text
origin               git+https://github.com/org/repo.git
○ repo-67o P2 Draft the README
```

Look for the ID from the first computer. Use it to check the issue's history.

```bash
bd history repo-67o
```

You should see the original creation entry. Continue with
[Day-to-day sync](#day-to-day-sync).

### Manual path (if bootstrap fails)

If the automatic lookup fails, use `bd init --remote` in a **fresh,
uninitialized clone**. Keep any existing workspace intact. If bootstrap
reported `Database already exists`, check `bd dolt status` and
`bd dolt remote list` there before deciding how to proceed.

**Step 1. Confirm the remote has beads data**

```bash
git ls-remote origin refs/dolt/data
```

If the command fails or the ref is absent, stop and confirm the remote
with your team. Initializing against a remote without Beads history can
create an empty local database.

**Step 2. Initialize from the verified remote**

Check the Git URL first.

```bash
git remote get-url origin
```

```text
https://github.com/org/repo.git
```

Use your repository's URL in place of the example. Remove any embedded
credentials first because Beads saves the URL in project configuration.

```bash
bd init --remote https://github.com/org/repo.git
```

This clones the Dolt data and persists `sync.remote`. You can skip
`bd dolt remote add`.

**Step 3. Verify**

```bash
bd dolt remote list
bd list
```

Check for `origin` and the issue ID from the first computer.

## Day-to-day Sync

Pull before starting work. Push after recording your changes.

```bash
bd dolt pull
bd ready
```

### Typical workflow

| First computer | Second computer |
| --- | --- |
| Create a bead and copy its ID. Run `bd dolt push`. | Run `bd dolt pull` and find that ID in `bd ready`. |
| | Claim it with `bd update <id> --claim`, complete the work, then run `bd close <id> --reason "Done"` and `bd dolt push`. |
| Run `bd dolt pull` and `bd show <id>`. Check for `closed`. | |

### Important rules

- A local commit stays on this machine until you push.
- `.beads/issues.jsonl` is an export. Use the remote for sync and a
  [separate backup](/getting-started/upgrading#back-up-first-with-the-binary-you-have-now)
  for recovery.

## Troubleshooting

### "no common ancestor" on push

The databases may have independent histories. Stop pushing, preserve both
copies and [identify the authoritative history](/recovery/init-safety#init-force-refused).
Deleting refs or forcing a push can lose work.

### "cannot merge with uncommitted changes" on pull

For ordinary local edits, review and commit them with `bd dolt commit`,
then retry `bd dolt pull`. If a migration failed, preserve the database
first and follow [upgrade recovery](/recovery/upgrade).

### "no store available" on push or commit

Check `bd version`, `bd where` and `bd dolt status`. If you're in a new
clone, check the bootstrap plan above.

### bd list shows nothing after clone

Check `bd list --all` for closed issues. Check that `bd dolt remote list`
names the expected source. Bootstrap leaves an existing database in place.
For a different history, keep this workspace and try a fresh clone.

### Stale lock files after crash

Leave files inside `.dolt/` alone, including `noms/LOCK`. See
[Database locked](/reference/troubleshooting#database-locked).

### "fatal: Unable to read current working directory"

Change to an existing project directory. If a bd-managed server lost
its working directory, coordinate a restart with its users.

## See Also

- [Sync Concepts](/core-concepts/sync-concepts) — The conceptual model behind this setup (why Dolt is the source of truth, what JSONL is for)
- [Quick Start](/getting-started/quickstart) — Getting started with beads
- [Dolt Backend for Beads](/architecture/dolt) — Dolt backend details, server modes, federation, remote types, and sync modes
- [Installation](/getting-started/installation) — Installation for all platforms

## Attribution

This guide was inspired by [@leonletto](https://github.com/leonletto)'s community setup guide at [leonletto.github.io/thrum](https://leonletto.github.io/thrum/docs.html#guides/beads-setup.html), which documented the end-to-end setup and sync process including the manual bootstrap workflow. Thanks for contributing to the beads community!
