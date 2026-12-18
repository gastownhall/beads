---
title: FAQ
description: Common questions about beads and how to use it effectively
---

## General

### What is beads?

Beads (`bd`) is a self-hosted issue tracker for you and your coding agents.
It uses dependencies to [show which issues are ready](/core-concepts/index).
Agents in one workspace share a database. Teammates in separate clones
see changes after [pushing and pulling](/getting-started/sync-setup).

### Why beads instead of GitHub Issues or Jira?

GitHub Issues and Jira give teams a web UI for discussion and planning.
Beads lets an agent work offline, find unblocked issues with `bd ready`
and record where it discovered new work with `discovered-from`.
See [Dependencies](/core-concepts/dependencies) for examples.

### Can I use Beads alongside GitHub Issues or Jira?

Yes. You can keep public discussion in your existing tracker and use
Beads to find ready work locally, record discoveries and hand work to
another agent. [Import selected issues or sync a project](#migration).
If both systems accept edits, agree on who resolves conflicts.

### How is beads different from Taskwarrior?

Taskwarrior is excellent for personal task management. Beads is built for
coding agents that share work. An agent can claim an issue, leave notes
and [resume in another session](/getting-started/agents). You can query
the underlying SQL database and sync its history through a Git remote.

### Can I use beads without AI agents?

Absolutely. Beads is a good CLI issue tracker for humans too — `bd ready` is useful for anyone managing dependencies. Think of it as "Taskwarrior meets git."

### What does "beads" stand for?

Nothing specific — it's a metaphor for linked work items, like beads on a string.

### Is beads production-ready?

Beads is a 1.x product used in production for AI-assisted development.
For a shared deployment, test your [backup and restore procedure](/recovery/upgrade#restore-a-backup)
and [coordinate upgrades](/getting-started/upgrading#shared-servers) across clients.
The [HTTP backend](/cli-reference/serve) is experimental.

### How do I protect my work?

For a local embedded database, configure `bd backup init <path>` once
outside the workspace and run `bd backup sync` to update the backup.
Before an upgrade, keep a separate [rollback copy](/getting-started/upgrading#back-up-first-with-the-binary-you-have-now).
A sync remote can receive the same migration, and a JSONL export omits
history and audit events.

### Does bd collect usage metrics?

`bd` collects anonymous command-usage metrics. Each event is a `cli_command`
record carrying only the command name; each batch also carries the bd version
and OS platform, keyed by a machine-derived, HMAC-protected distinct ID. No
email, repo path, remote URL, issue content, or user-supplied strings are
collected. Events are written under `~/.beads/eventsData` and POSTed to
`https://gastownhall-eventsapi.com/mp/collect`.

Metrics are enabled by default (opt-out). The friendliest way to see or change
them is `bd metrics` (`bd metrics on` / `bd metrics off` / `bd metrics example`),
which takes effect on the next command with no restart. `BD_DISABLE_METRICS=1`
still works as a one-off, shell-scoped override. The cross-tool
[`DO_NOT_TRACK`](https://donottrack.sh/) standard is honored as a disable-only
opt-out: `DO_NOT_TRACK=1` opts out, while a falsey or empty value
(`DO_NOT_TRACK=0`, `false`, or unset-but-present) falls through to your saved
`bd metrics` preference instead of forcing metrics back on. `BD_DISABLE_METRICS`
is the bidirectional override and takes precedence when both are set.

## Architecture

### Why Dolt instead of plain SQLite or flat files?

Dolt is a version-controlled SQL database — git semantics at the database level:

- **Version-controlled SQL**: full SQL queries with branch, diff, and merge built in
- **Cell-level merge**: concurrent changes merge automatically at the field level
- **No separate sync format**: `bd dolt push` / `bd dolt pull` move history natively
- **Multi-writer**: server mode supports concurrent agents
- **Portable**: `bd export` produces JSONL for migration and interoperability

See [Dolt architecture](/architecture/dolt) for the detailed analysis.

### Why hash-based IDs instead of sequential?

Different clones can pick the same next number offline. Hash IDs let
each clone generate an ID independently and reduce the chance of a collision.
For example, one clone might create `bd-a1b2` for “Add OAuth” while
another creates `bd-f14c` for “Add Stripe”. Both IDs survive the merge.
See [Hash IDs](/core-concepts/hash-ids) and [Adaptive IDs](/core-concepts/adaptive-ids).

### What are hierarchical child IDs?

A child ID such as `bd-a3f8.1` identifies its parent epic, `bd-a3f8`.
Create an epic and look for its ID in the first line of output.

```bash
bd create "Auth system" -t epic
```

```text
✓ Created issue: beads-demo-efh — Auth system
```

Use the ID you received in place of `beads-demo-efh`.

```bash
bd create "Login UI" --parent beads-demo-efh
bd create "Validation" --parent beads-demo-efh
```

Each child's ID starts with its parent's ID.

```text
✓ Created issue: beads-demo-efh.1 — Login UI
✓ Created issue: beads-demo-efh.2 — Validation
```

Use `bd dep add` when one issue has to wait for another.

### Embedded mode or server mode — which am I running?

The default `bd init` uses **embedded mode**: Dolt runs in-process inside `bd`, data lives at `.beads/embeddeddolt/`, and there is no server, port, or PID file to manage. This is the right mode for solo work, CI/CD, and single-agent setups.

Run `bd dolt status` to see the engine and data location. **Server mode** (`bd init --server`) uses a Dolt SQL server. Its local data directory defaults to `.beads/dolt/`. Switch to it when multiple processes need concurrent write access to the same database — for example several agents on one machine. See [Dolt architecture](/architecture/dolt) for setup and migration between modes.

## Usage

### Should I run bd init myself or have my agent do it?

You or your agent can run `bd init` in a new project. See the
[setup prompts](/getting-started/quickstart#initialize) and review any
files and Git commits it creates.
Joining a team? Run `bd bootstrap --dry-run` in the new clone and
[verify its source](/getting-started/sync-setup#cloning-to-a-new-computer).

### How do I sync issues across machines?

```bash
bd dolt push    # Push changes to the Dolt remote
bd dolt pull    # Pull changes from the Dolt remote
```

`bd init` auto-configures your git origin as the Dolt remote when present; use `bd init --remote <url>` for an explicit remote. See [Sync Setup](/getting-started/sync-setup).

### Do I need to run export/import manually?

Use `bd dolt pull` and `bd dolt push` for sync. Use `bd export` for
viewers and interchange. The [JSONL export](/core-concepts/sync-concepts)
can lag behind your database.

### What if my database feels stale after a colleague pushes changes?

```bash
bd dolt pull    # Fetch and merge updates from the Dolt remote
bd ready        # Shows fresh data
```

For federation setups, `bd federation sync` syncs with all configured peers. See [Federation](/multi-agent/federation).

### How do I handle merge conflicts?

Stop syncing and preserve both versions. Check `bd conflicts list` and
`bd conflicts show` with direct database access. [Resolve the conflicts](/recovery/merge-conflicts)
before pushing again.

### Can I track issues for multiple projects?

Yes — each project is completely isolated:

```bash
cd ~/project1 && bd init --prefix proj1
cd ~/project2 && bd init --prefix proj2
```

Each project gets its own `.beads/` directory and database, and `bd` auto-discovers the right one by walking up from your current directory (like git). To link work across projects, hydrate the other repo into your database (`bd repo add`, then `bd repo sync`) and add normal dependencies, or depend on another project's capability with an `external:<project>:<capability>` target — see [cross-repo routing](/multi-agent/routing).

In server mode, each project runs its own Dolt server by default. On machines with many projects you can opt into a single shared server (`bd init --shared-server`, or `export BEADS_DOLT_SHARED_SERVER=1`) that serves every project from `~/.beads/shared-server/`. See [Dolt architecture](/architecture/dolt).

### Can multiple agents work on the same repo?

Yes. Use distinct actor identities and [claim work](/getting-started/agents)
before editing. A shared server lets multiple agents coordinate against
the same database. Separate clones can claim the same issue offline.

### Does Beads work offline?

With a local database you can create, query and close issues offline.
Remote servers and tracker integrations need a connection. In a synced
clone, pull and reconcile changes when you reconnect before pushing.

### How do I use Beads in CI/CD?

Pin the CLI version. For a disposable project use `bd init --non-interactive`.
For a shared project [bootstrap a fresh clone](/getting-started/sync-setup)
with access to the remote. Read the queue with `bd ready --json`.
If migration is required, fail the job and [notify the operator](/getting-started/upgrading).

## Workflows

### What are formulas?

Declarative workflow templates in TOML or JSON. `bd cook` compiles a formula into a proto (a template epic), and `bd mol pour` instantiates the proto as a molecule of real, tracked beads. See [Formulas](/workflows/formulas).

### What are gates?

Async coordination primitives that block a workflow step until a condition clears:

- **Human gates** wait for approval
- **Timer gates** wait for a duration
- **GitHub gates** wait for CI runs or PR events

See [Gates](/workflows/gates).

### What's the difference between molecules and wisps?

Both are instantiated workflows made of real beads. **Molecules** (`bd mol pour`) are persistent — part of history, synced like any bead. **Wisps** (`bd mol wisp`) are ephemeral — flagged so they stay out of federation push and can be deleted wholesale (`bd purge`, `bd mol wisp gc`) once closed. Use molecules for work worth referencing later, wisps for operational loops like release checklists and health patrols. See [Molecules](/workflows/molecules) and [Wisps](/workflows/wisps).

## Integrations

### Should I use the CLI or MCP?

Use the CLI when your agent can run shell commands. A client without
shell access can use the [MCP server](/integrations/mcp-server).
The server itself still needs `bd` installed.

### How do I integrate with my editor?

Run `bd setup --list`, choose the matching recipe and follow
[Agent and IDE setup](/getting-started/ide-setup).

### Can beads import from GitHub Issues?

Yes — `bd github sync --pull-only` imports issues in bulk (`bd github pull <refs>` cherry-picks specific ones), and `bd github sync` keeps beads and GitHub in sync bidirectionally. See the [bd github reference](/cli-reference/github).

## Migration

### How do I migrate from GitHub Issues, Jira, or Linear?

Set [integration credentials](/reference/configuration#integration-configuration)
in your environment. Pull with [`bd github sync --pull-only`](/cli-reference/github),
[`bd jira sync --pull`](/cli-reference/jira) or [`bd linear sync --pull`](/cli-reference/linear).
For Notion, [connect and preview](/integrations/notion) first.

For any other tracker: export from it (usually CSV or JSON), convert to beads' JSONL format, and run `bd import <file>`. See [examples](https://github.com/gastownhall/beads/tree/main/examples) for scripting patterns.

### Can I export back out of beads?

For GitHub, Jira, and Linear, use the same integrations in the push direction — `bd github sync --push-only`, `bd jira sync --push`, or `bd linear sync --push` for everything, or `bd <tracker> push <ids>` for specific beads. For anything else, `bd export -o issues.jsonl` produces JSONL you can convert with a script and feed to the target system's API.

## Performance

### How does beads handle scale?

Beads stores issues in a Dolt SQL database. For a large project,
use `bd count` to count matching issues without printing every row.
If commands slow down, [check database size and query times](/reference/troubleshooting#slow-queries)
before deciding whether to split the project.

### What if my database gets too large?

Inspect `bd stats` and `bd list --status closed`. Preview maintenance
with `bd gc --dry-run`. Running [`bd gc`](/cli-reference/gc) can delete
closed issues and squash history. Review what would change and
[back up first](#how-do-i-protect-my-work).

## Use Cases

### Can I use beads for non-code projects?

Sure — beads is just an issue tracker. Writing projects (chapters as issues, outlines as dependencies), research (papers, experiments), home projects (renovations with blocking tasks) — any workflow with dependencies works, and the agent-friendly design fits any AI-assisted workflow.

## Technical

### What dependencies does beads have?

Official embedded builds include Dolt. Server mode needs a Dolt CLI and
server at 2.6.0 or newer for 1.4.0. Git-backed sync also needs Git. See
[Installation](/getting-started/installation) for platform requirements.

### Can I query the database directly?

Use `bd query` for compound filters, `bd sql` for SQL or
[JSON output](/reference/json-schema) to integrate with other tools.

### Does beads support Windows?

Yes — native Windows support, no MSYS or MinGW required. A PowerShell script installs prebuilt releases, and everything works with Windows paths. See [Installation](/getting-started/installation#windows-11).

Because `bd.exe` is a native binary, two integration details catch people out: Node programs cannot spawn the npm `bd.cmd` shim without a shell, and `/tmp` paths that reach `bd` unconverted — from Node, scripts, or config values — resolve to the drive root, not Git Bash's `/tmp`. Both are covered under [Platform-Specific Issues](/reference/troubleshooting#platform-specific-issues).

### Can I use beads with git worktrees?

Yes. Linked worktrees normally share the main workspace. Check `bd where`
from each worktree. See [Worktrees](/reference/worktrees) if they differ.

## Troubleshooting

### Why is the Dolt server not starting?

Check [server diagnostics](/reference/troubleshooting#server-not-starting).
Embedded mode has no server to start.

### Why aren't my changes syncing?

Check `bd dolt remote list` and `bd dolt status`. A Git push alone
doesn't publish issue changes. See [Sync failures](/recovery/sync-failures).

### What's the difference between database corruption and ID collisions?

These are two distinct integrity issues:

**Logical consistency** — same ID assigned to different issues, wrong-prefix bugs, branch divergence. Check the affected IDs and project. In server mode, start with `bd doctor`. Embedded mode runs only `bd doctor --check=artifacts`, `--check=conventions` and `--check=pollution`.

**Physical corruption** — disk failures, power loss, or multiple processes writing to an embedded database simultaneously. `bd doctor --fix` does not rebuild a damaged store, and deleting the data directory destroys any work your remote or backups lack. Follow [Engine won't open](/recovery/database-corruption#engine-wont-open): preserve the damaged store and its configuration first, then recover into a fresh store from a Dolt remote, a Dolt-native backup, or a JSONL export.

For multi-writer scenarios, use server mode so concurrent access goes through the server instead of racing on files.

### How do I report a bug?

1. Check existing issues: https://github.com/gastownhall/beads/issues
2. Include `bd version`, `bd info --json`, and reproduction steps
3. File at: https://github.com/gastownhall/beads/issues/new

## Getting Help

### Where can I get more help?

- **Documentation**: [Quickstart](/getting-started/quickstart), [Advanced Features](/reference/advanced), [README](https://github.com/gastownhall/beads/blob/main/README.md)
- **Troubleshooting**: [Troubleshooting guide](/reference/troubleshooting) and the [recovery runbooks](/recovery/index)
- **Examples**: [examples/](https://github.com/gastownhall/beads/tree/main/examples)
- **GitHub Issues**: [Report bugs or request features](https://github.com/gastownhall/beads/issues)
- **GitHub Discussions**: [Ask questions](https://github.com/gastownhall/beads/discussions)

### How can I contribute?

Contributions are welcome. See [CONTRIBUTING.md](https://github.com/gastownhall/beads/blob/main/CONTRIBUTING.md) for guidelines, test instructions, and the development workflow.

### Where's the roadmap?

See the [project roadmap](https://github.com/gastownhall/beads/blob/main/ROADMAP.md)
and [open issues](https://github.com/gastownhall/beads/issues).
