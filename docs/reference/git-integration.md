---
title: Git Integration
description: How bd uses git for hosting and hooks, including hook installation, external hook managers, worktrees, and branch workflows.
---

How beads integrates with git.

## Overview

Beads uses git for:
- **Project hosting** - Your code repository also hosts beads configuration
- **Hooks** - Auto-sync on git operations

Data storage and sync are handled by Dolt (a version-controlled SQL database) —
see [Sync Concepts](/core-concepts/sync-concepts) for how issue data moves
between machines.

## File Structure

```
.beads/
├── config.yaml        # Project config (git-tracked)
├── metadata.json      # Backend metadata (git-tracked)
├── .gitignore         # Written by bd init (git-tracked)
├── embeddeddolt/      # Dolt database — embedded mode, the default (gitignored)
└── dolt/              # Dolt database — server mode (gitignored)
```

`bd init` writes `.beads/.gitignore` to keep the database directory and
runtime files out of git. Never track the database directory
(`.beads/embeddeddolt/` or `.beads/dolt/`) in git or via Git LFS.

A `.beads/.gitignore` that an older bd wrote can lack patterns a newer bd
adds. In server mode, `bd doctor` reports the file as outdated, and
`bd doctor --fix` appends the missing patterns, keeping your own rules, and
untracks runtime files that were already committed. Embedded mode (the
default) and proxied-server mode do not run these checks: there, add the
missing patterns to `.beads/.gitignore` by hand and run `git rm --cached`
on any runtime file already committed.

## Git Hooks

### Installation

`bd init` installs hooks by default (skip with `bd init --skip-hooks`). To
install or refresh them manually:

```bash
bd hooks install
```

Installed hooks are thin shims that call `bd hooks run <hook-name>`. Upgrading
`bd` automatically updates the delegated behavior inside that command; the
shim's generated shell policy remains installed content and changes only when
the hook is installed or refreshed:

| Hook | What it does |
|------|--------------|
| `pre-commit` | Runs chained hooks; when `export.auto` is enabled, exports `.beads/issues.jsonl` so it lands in the same commit |
| `post-merge` | Runs chained hooks; imports JSONL only as a legacy fallback when no Dolt remote is configured — with `sync.remote` set, `bd dolt pull` is the canonical sync |
| `pre-push` | Runs chained hooks before push |
| `post-checkout` | Runs chained hooks after branch checkout |
| `prepare-commit-msg` | Adds an `Executed-By:` agent identity trailer when an agent (`BD_ACTOR`) makes the commit |

The shims use section markers to coexist with existing hooks — content
outside the markers is preserved across installs and upgrades. Install
variants:

```bash
bd hooks install --beads    # Install to .beads/hooks/ (recommended for the Dolt backend)
bd hooks install --shared   # Install to .beads-hooks/ (versioned, shareable with the team)
bd hooks install --chain    # Run existing hooks before bd hooks
```

When `bd` is not on the hook's `PATH` (a GUI git client, cron, or a minimal
shell), the hook section still runs the chained `<hook-name>.old` next to the
hook, which `bd hooks run` would otherwise have run, and fails the git
operation only when that chained hook fails. As in `bd hooks run`, a
`<hook-name>.old` that is itself a beads hook (a managed section, a shim, an
inline hook, or a hook that calls `bd hooks run`) is skipped, as is one that
is missing or not an executable file. Hook sections installed before
this behavior skip the chained hook when `bd` is missing; run
`bd hooks install` once to refresh them.

Hook installation is worktree-aware: `bd` resolves the shared git directory,
so installing from a linked worktree works.

In releases after v1.3.2, `bd hooks install` (and the hook install `bd init`
runs) refuses a hooks directory that is itself a symlink, including a dangling
one, in every mode: `.git/hooks`, a `core.hooksPath` directory, `.beads-hooks/`
and `.beads/hooks/`. It refuses before copying existing hooks, writing any
hook, or changing `core.hooksPath`, because each write would land in the
link's target. Replace the symlink with a real directory and re-run. A symlink
higher up the path, such as a `.beads` directory that links to external
storage, is still supported.

#### Hooks written in another language

The section `bd` adds is POSIX shell, so it only goes into shell hooks. A hook
whose shebang names another interpreter (for example a pre-commit or prek
`#!/usr/bin/env python3` pre-push hook, or a Node, Ruby, or fish script) is
left byte-for-byte as it is, with no `.backup`, and `bd hooks install` names it
in a warning on stderr. The other hooks install as usual, and the command
reports the skipped hook in its output (`skipped_hooks` with `--json`). Hooks
with no shebang, and shell shebangs such as `sh`, `bash`, `zsh`,
`env -S bash -e` or `busybox sh`, keep the shell section.

To run `bd` from such a hook, have the hook call
`bd hooks run <hook-name>` itself, passing it the hook's arguments and stdin.
A hook that already does this is left alone without a warning.

If an earlier install appended `bd`'s section to a non-shell hook, the next
`bd hooks install`, `bd migrate hooks --apply` or `bd doctor --fix` removes
complete, well-formed sections and keeps every other byte. It never restores
an old `.backup` over the hook and never retires its `.old`/`.backup`
sidecars. A section counts as `bd`'s only while the code between its markers
is exactly the shell code some `bd` version wrote there, from
`if command -v bd` to its closing `fi`. Blank lines, comments and indentation
do not count, and a section left with only comments is removed too. If you
changed a line of that code, added one of your own anywhere between the
markers, or replaced the code, for example with a port to the hook's own
language, `bd` leaves the hook as it is: install warns and names the section,
and migration has nothing to do. When the markers are incomplete, out of
order, nested or not on lines of their own, or the hook is a binary, `bd`
changes nothing: install warns, and migration stops with a blocking error that
asks you to remove the section by hand. A legacy `bd` shim whose saved `.old` or
`.backup` hook is a non-shell script gets that script back as the active
hook, without the shell section. As for a shell hook, the sidecars are then
retired to `.old.migrated` and `.backup.migrated`, so `bd hooks run` does not
run the script a second time.

### Status

```bash
bd hooks list
```

### Uninstall

```bash
bd hooks uninstall
```

In releases after v1.3.2, uninstall refuses a hooks directory that is itself a
symlink, before editing any hook or resetting `core.hooksPath`. In a real
hooks directory it leaves a symlinked hook and its target untouched, and it
restores a `<hook>.backup` only when that backup is a regular file; each
skipped entry is named in a warning, and the other hooks are uninstalled as
usual.

### External Hook Managers

bd detects these external git hook managers and checks whether their config
calls `bd hooks run`:

- [lefthook](https://lefthook.dev/) — YAML/TOML/JSON config
- [husky](https://typicode.github.io/husky/) — `.husky/` directory scripts
- [pre-commit](https://pre-commit.com/) — `.pre-commit-config.yaml`
- [prek](https://prek.j178.dev/) — Rust-based pre-commit alternative (same config)
- [hk](https://hk.jdx.dev/) — fast hook manager using Pkl config
- [overcommit](https://github.com/sds/overcommit) — Ruby-based (detection only)
- yorkie — detection only
- [simple-git-hooks](https://github.com/toplenboren/simple-git-hooks) — lightweight JS (detection only)

`bd doctor` reports whether a detected manager is integrated with bd, and
`bd doctor --fix` reinstalls the hooks with `--chain` so the manager's
existing hooks keep running.

For config-driven managers, add bd steps directly. Example `hk.pkl`:

```pkl
hooks {
    ["pre-commit"] {
        steps {
            ["bd-pre-commit"] {
                check = "bd hooks run pre-commit"
            }
        }
    }
    ["post-merge"] {
        steps {
            ["bd-post-merge"] {
                check = "bd hooks run post-merge"
            }
        }
    }
    ["pre-push"] {
        steps {
            ["bd-pre-push"] {
                check = "bd hooks run pre-push \"$@\""
            }
        }
    }
}
```

### Hook Timeout

The hook shim applies a soft deadline to `bd hooks run` when a compatible
helper is available. It
uses `timeout` or `gtimeout` only after a successful identity probe for GNU
coreutils or uutils coreutils (same command line, same exit status), avoiding
the incompatible `timeout.exe` that native Windows can place on `PATH`. At the
configured deadline the coreutils helper sends `TERM` to `bd` and its process
group, which holds the chained hook and the `bd export` or `bd import` that
`bd` waits on. Without one, the Perl fallback runs `bd` in a process group of
its own and does the same, then sends the group `KILL` if `bd` is still
running two seconds later. A Ctrl-C, hangup, or `TERM` that reaches the hook
is passed on to that group. On Git for Windows a coreutils `timeout` (GNU or
uutils) is the preferred deadline backend.

The default deadline is **300 seconds** (5 minutes), which accommodates chained
pre-commit pipelines (eslint, prettier, TypeScript compilation). Override it
with the `BEADS_HOOK_TIMEOUT` environment variable:

```bash
# Set a longer timeout (in seconds)
export BEADS_HOOK_TIMEOUT=600  # 10 minutes

# Or set it per-invocation
BEADS_HOOK_TIMEOUT=600 git commit -m "..."
```

The value must be a positive whole number of seconds. Invalid values and zero
produce a warning and use the 300-second default. These are soft process
deadlines, not process-tree containment: a process that ignores `TERM` can
outlive them. Both helpers run `bd` outside the terminal's foreground process
group, so a chained hook that reads from the terminal is stopped until the
deadline ends it. If neither a coreutils timeout nor Perl is available, the hook
warns and runs directly without a deadline; that last-resort path can hang until
the hook itself returns.

Already-installed hook sections are not refreshed automatically. After upgrading
to a release that changed the generated timeout probe — the name-only check,
the uutils coreutils banner, or the Perl fallback that could not stop `bd`
([#7753](https://github.com/gastownhall/beads/issues/7753)) — run
`bd hooks install` once to refresh
already-installed canonical hook sections. Automatic generated-policy adoption is
tracked separately.

When the timeout is reached, beads prints a warning and lets the git
operation proceed, unless the deadline may have cut short a chained gate. For
`pre-commit` and `pre-push`, when an executable `<hook-name>.old` that is not
itself a beads hook sits next to the hook, the chained hook's result is not
known: `bd` runs that chain and was stopped mid-wait, so the chain may have
passed before beads' own work hung, been cut short, or never started. The hook
therefore refuses: it exits with
the timeout helper's status (124 for coreutils, 142 for Perl) and says the
chained hook is not known to have passed. Raise `BEADS_HOOK_TIMEOUT`, or use
`--no-verify` to skip hooks on purpose. The other hooks, and gate hooks with
no chained hook, keep warning and continuing.

## Conflict Resolution

Dolt handles merge conflicts at the database level using its built-in
merge capabilities. When conflicts arise during sync, Dolt identifies
conflicting rows and allows resolution through SQL.

```bash
# Check for and fix conflicts
bd doctor --fix
```

## Protected Branches

Dolt stores data under `refs/dolt/data`, separate from Git refs. This means
beads data does not conflict with protected Git branches, and no separate
`beads-sync` branch or protected-branch exception is needed. On new projects
with a Git `origin`, `bd init` configures that origin as the Dolt remote
automatically.

See [Protected Branches](/reference/protected-branches) for the full
workflow, including legacy `beads-sync` cleanup.

## Git Worktrees

Beads works in Git worktrees without extra setup. Linked worktrees discover the
repository's `.beads` workspace and sync issue data through Dolt:

```bash
# In a linked worktree
bd create "Task"
bd list
bd dolt pull
bd dolt push
```

All worktrees share the repository's `.beads` workspace: discovery follows
`BEADS_DIR` if set, then the main repository's `.beads`, preventing database
duplication across worktrees. Use `bd where` as the authoritative check for
which workspace is active — a local `./.beads` may legitimately be absent in
a worktree. Embedded mode (the default) serves one writer at a time; for
concurrent writers across worktrees, use server mode. See
[Git Worktrees](/reference/worktrees) for the full guide.

Older beads versions documented a `sync.branch` workflow that created hidden
Git worktrees. That workflow has been removed; current sync uses Dolt remotes.

## Branch Workflows

### Feature Branch

```bash
git checkout -b feature-x
bd create "Feature X" -t feature
# Work...
bd dolt push
git push
```

### Fork Workflow

```bash
# In fork
bd init --contributor   # Interactive wizard
# Work in separate planning repo...
bd dolt push
```

The contributor wizard keeps issue data in a separate planning repository,
leaving the upstream repo without any `.beads/`. Best for open source
contributors, solo developers, and private task tracking on public repos.

`bd init` auto-detects forks and offers to configure `.git/info/exclude`
(`--setup-exclude`) so beads files stay local. Set the role without prompting
via `--role contributor` or `--role maintainer` (the default in
non-interactive mode).

### Team Workflow

```bash
bd init --team
# All team members share the Dolt database
bd dolt pull   # Pull latest changes from Dolt remote
bd dolt push   # Push your changes to Dolt remote
```

Best for teams on protected branches and review-before-merge policies. See
[Multi-Repo Migration](/multi-agent/multi-repo-migration) for multi-repo
patterns.

### Duplicate Detection

After merging branches:

```bash
bd duplicates --auto-merge
```

## Branchless Workflows (Jujutsu / jj)

Beads works with branchless VCS tools like
[Jujutsu (jj)](https://martinvonz.github.io/jj/). Since beads data is stored
in Dolt (not git branches), there is no dependency on the "current branch"
concept.

### What Works Without Hooks

All core beads functionality works without git hooks:

| Feature | Hooks Required? | Notes |
|---------|----------------|-------|
| `bd create`, `bd update`, `bd close` | No | Core CRUD uses Dolt directly |
| `bd ready`, `bd list`, `bd show` | No | Read-only queries |
| `bd dolt push` / `bd dolt pull` | No | Dolt-native sync, independent of git |
| `bd onboard`, `bd doctor` | No | Diagnostics and onboarding |
| Agent identity trailers | Yes | `prepare-commit-msg` hook adds `Executed-By:` to commits |
| Hook chaining | Yes | Preserves existing pre-commit, post-merge hooks |

To skip hooks entirely during init:

```bash
bd init --skip-hooks
```

### What Works Without AGENTS.md

The AGENTS.md file generated by `bd init` provides AI agent instructions. If
you manage your own agent instructions or don't want beads to modify tracked
files:

```bash
bd init --skip-agents    # Skip AGENTS.md and Claude/Codex setup generation
bd init --stealth        # Full invisible mode (also skips hooks + agents)
```

### Jujutsu Setup

**Colocated repos** (`jj git init --colocate`): Git hooks work normally.
Beads installs simplified hooks (`pre-commit` and `post-merge` only, no
staging logic).

**Pure jj repos** (no git): Since jj doesn't have native hooks yet, set up
push aliases:

```toml
# ~/.config/jj/config.toml
[aliases]
push = ["util", "exec", "--", "sh", "-c", "bd dolt commit && bd dolt push && jj git push \"$@\"", ""]
```

Then use `jj push` instead of `jj git push`.

## Best Practices

1. **Install hooks** - `bd hooks install`
2. **Push regularly** - `bd dolt push` at session end
3. **Pull before work** - `bd dolt pull` to get latest issues
4. **Use normal Git worktrees** - no sync branch is required
