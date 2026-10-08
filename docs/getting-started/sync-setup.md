---
title: Sync Setup Guide
description: "Set up Dolt sync so issue data follows you across machines: remotes, bootstrapping a clone, and day-to-day push and pull"
---

Set up beads with Dolt sync so your issues follow you across computers. Teammates see changes after pushing and pulling. Two clones can claim the same issue before syncing.

## Prerequisites

Embedded mode includes Dolt. Server mode also needs the Dolt CLI and server.

| Tool | Version | Install |
|------|---------|---------|
| **bd** (beads CLI) | 1.4.1 | See [Installation](/getting-started/installation) |
| **Dolt** | 2.6.0 or newer (`bd` refuses older); install the pinned version, not "latest" | See [Which Dolt version to install](/architecture/dolt#which-dolt-version-to-install) |

Verify the installed versions:

```bash
bd version
dolt version   # server mode only (2.6.0 or newer)
```

Install a specific Dolt version rather than `releases/latest`. On Dolt 2.3.0
and 2.3.1 a few percent of freshly created databases come up with `CALL
DOLT_RESET('--hard')` broken for the life of the server process, which breaks
`bd flatten`, `bd compact` in v1.3.2 and earlier, and the rollback behind
`bd dolt pull`;
separately, the upstream `latest` URL can resolve to a *lower* version than
one released days earlier.
[Which Dolt version to install](/architecture/dolt#which-dolt-version-to-install)
has the measurements, the install command, and how to check a database you
already have.

## Initial Setup (First Computer)

### 1. Initialize beads

Joining a team? Skip to [Cloning to a New Computer](#cloning-to-a-new-computer). For a new database, share the `bd init` setup commit through Git.

```bash
cd your-project
bd init
```

This creates the `.beads/` directory with a Dolt database. If the git repo has
an `origin` remote, `bd init` also configures a Dolt remote named `origin`
pointing at that same git URL. Dolt stores issue data under `refs/dolt/data`,
separate from normal source branches.

### 2. Create some issues

```bash
bd create "Set up CI pipeline" -p 1 -t task
bd create "Add authentication" -p 2 -t feature
bd list
```

### 3. Verify or add a Dolt remote

In a normal git repo with `origin`, this should already be configured:

```bash
bd dolt remote list
# Expected: origin  <your git origin URL>
```

If the repo had no `origin` during init, point beads at your Git remote for
sync. Choose one URL:

```bash
# GitHub (SSH — recommended)
bd dolt remote add origin git+ssh://git@github.com/org/repo.git

# GitHub (HTTPS)
bd dolt remote add origin git+https://github.com/org/repo.git

# Other options: DoltHub, S3, GCS, local path
# See the Dolt backend guide below for remote types
```

### 4. Push your issues

Check the remote URL first. This publishes issue history to everyone with access to the remote.

```bash
bd dolt push
```

Verify the push worked:

```bash
git ls-remote origin | grep dolt
# Expected: <hash>  refs/dolt/data
```

## Existing Projects Without a Dolt Remote

Projects initialized by older versions of `bd init` may have a local embedded
Dolt database and a committed `.beads/issues.jsonl`, but no Dolt remote. Fix
that from the machine whose local database is authoritative. Check `git ls-remote origin refs/dolt/data` first. If the ref already exists, verify the history before pushing.

```bash
bd dolt remote list
bd export -o .beads/issues.pre-remote.jsonl   # optional issue audit export
bd dolt remote add origin git+ssh://git@github.com/org/repo.git
bd dolt push
```

`bd dolt remote add origin ...` writes `sync.remote` to `.beads/config.yaml`.
Commit and push that config file with your normal git workflow. Other clones can
then run `bd bootstrap` in a fresh clone, or `bd dolt pull`
when they already have the right database.

`sync.remote` and `sync.git-remote` must be remote URLs. bd refuses a value
that begins with `-`, and an `ssh://` URL whose user name or host begins with
`-`, before passing it to git, Dolt or ssh, so no part of it can be parsed as
a command-line option.

## Cloning to a New Computer

When you clone a repo that already has beads data on the remote, a standard `git clone` does **not** fetch `refs/dolt/data`. You need to bootstrap the Dolt database.

### Quick path: bd bootstrap

In a fresh clone, preview the database source first:

```bash
git clone git@github.com:org/repo.git
cd repo

bd bootstrap --dry-run
```

Check the remote URL and database name. If the plan proposes an empty database, stop and check the remote. Otherwise run:

```bash
bd bootstrap
```

`bd bootstrap` auto-detects `refs/dolt/data` on origin, clones the Dolt database, and configures the remote. Verify with:

```bash
bd list          # should show your issues
bd history <id>  # should show history for a specific issue (needs one of your own IDs)
```

If `bd bootstrap` succeeds, you're done — skip to [Day-to-day Sync](#day-to-day-sync).

### Manual path (if bootstrap fails)

If `bd bootstrap` doesn't work (older bd versions, unusual remote configs), follow
these steps instead. `bd init` defaults to embedded mode, where there is no Dolt
server to stop or start — the steps below use `bd init`'s own `--remote` flag,
which clones the remote's Dolt data in one step regardless of storage mode.

**Step 1: Confirm the remote has beads data**

```bash
git ls-remote origin refs/dolt/data
# Expected: <hash>  refs/dolt/data
```

**Step 2: Initialize beads, cloning from the remote**

```bash
bd init --remote git@github.com:org/repo.git
```

This clones the Dolt data from the remote's `refs/dolt/data` and persists
`sync.remote`, so no separate `bd dolt remote add` step is needed afterward. If
the remote genuinely has no Dolt data yet, `bd init` falls back to a fresh local
database and says so.

**Step 3: Verify**

```bash
bd dolt remote list   # should show origin
bd list               # should show your issues
```

## Day-to-day Sync

Once set up on both machines, sync is two commands:

```bash
# Push your changes to the remote
bd dolt push

# Pull changes from the remote
bd dolt pull
```

### Typical workflow

```
Machine A                          Machine B
─────────                          ─────────
bd create "New task" -p 1
✓ Created issue: bd-a1b2 — New task
bd dolt push
                                   bd dolt pull
                                   bd update bd-a1b2 --claim
                                   bd close bd-a1b2 --reason "Done"
                                   bd dolt push
bd dolt pull
bd list --all                      # sees the closed task
```

### Important rules

- **Always use `bd dolt ...` commands** — never run raw `dolt` CLI commands while the Dolt server is running. It causes journal corruption.
- **Commit before pulling** — if you have uncommitted working set changes, `bd dolt pull` will fail with "cannot merge with uncommitted changes". Run `bd dolt commit` first.
- **Push before switching machines** — unpushed changes only exist locally.
- **Do not use JSONL as sync** — `.beads/issues.jsonl` is an export for viewers and interchange. It is not the source of truth, not a full database backup, and cannot safely reconcile deletes or pruning.

## Troubleshooting

### "no common ancestor" on push

The databases may have independent histories. Stop pushing, preserve both
copies and [identify the authoritative history](/recovery/init-safety#init-force-refused).
Deleting refs or forcing a push can lose work.

### "cannot merge with uncommitted changes" on pull

Commit your working set first:

```bash
bd dolt commit
bd dolt pull
```

### "no store available" on push or commit

Check `bd version`, `bd where` and `bd dolt status`. Before replacing an older binary, [back up the database](/getting-started/upgrading).

### bd list shows nothing after clone

Check `bd list --all` and `bd dolt remote list`. In a fresh clone, [preview bootstrap](#cloning-to-a-new-computer). `bd bootstrap` leaves an existing database untouched.

### Stale lock files after crash

Let running commands finish and stop active clients normally. See [Database locked](/reference/troubleshooting#database-locked).

**WARNING**: Do NOT manually remove files inside `.dolt/` directories (including
`noms/LOCK`). These are Dolt-internal files and removing them **will cause
unrecoverable data corruption**. Dolt manages these files itself.

### "fatal: Unable to read current working directory"

The Dolt server's working directory no longer exists (common after branch switches). Restart it:

```bash
bd dolt stop
bd dolt start
```

## See Also

- [Sync Concepts](/core-concepts/sync-concepts) — The conceptual model behind this setup (why Dolt is the source of truth, what JSONL is for)
- [Quick Start](/getting-started/quickstart) — Getting started with beads
- [Dolt Backend for Beads](/architecture/dolt) — Dolt backend details, server modes, federation, remote types, and sync modes
- [Installation](/getting-started/installation) — Installation for all platforms

## Attribution

This guide was inspired by [@leonletto](https://github.com/leonletto)'s community setup guide at [leonletto.github.io/thrum](https://leonletto.github.io/thrum/docs.html#guides/beads-setup.html), which documented the end-to-end setup and sync process including the manual bootstrap workflow. Thanks for contributing to the beads community!
