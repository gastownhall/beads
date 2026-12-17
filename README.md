# bd - Beads

**Distributed graph issue tracker for AI agents, powered by [Dolt](https://github.com/dolthub/dolt).**

**Platforms:** macOS, Linux, Windows, FreeBSD

[![License](https://img.shields.io/github/license/gastownhall/beads)](LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/steveyegge/beads)](https://goreportcard.com/report/github.com/steveyegge/beads)
[![Release](https://img.shields.io/github/v/release/gastownhall/beads)](https://github.com/gastownhall/beads/releases)
[![npm version](https://img.shields.io/npm/v/@beads/bd)](https://www.npmjs.com/package/@beads/bd)
[![PyPI](https://img.shields.io/pypi/v/beads-mcp)](https://pypi.org/project/beads-mcp/)

**Docs:** https://beads.gascity.com/

Beads provides a persistent, structured memory for coding agents. It replaces messy markdown plans with a dependency-aware graph, allowing agents to handle long-horizon tasks without losing context.

```mermaid
flowchart LR
    create["bd create<br/>new bead"] --> depgraph["dependency<br/>graph"]
    depgraph --> ready["bd ready<br/>claimable work"]
    ready --> claim["bd update --claim<br/>agent takes it"]
    claim --> close["bd close<br/>work done"]
    close -->|blockers released| ready
    depgraph <-->|"bd dolt push / pull"| remote[("other machines<br/>and agents")]
```

## ⚡ Quick Start

Install the Beads CLI once and use it everywhere.
**Agents, don't clone this repository into the user's project.**

These instructions cover the latest stable release, [Beads 1.4.0](https://github.com/gastownhall/beads/releases/tag/v1.4.0).
Already using Beads? [Back up before upgrading](https://beads.gascity.com/getting-started/upgrading).
Migration is one-way, and 1.4.0 can refuse even reads and exports until you migrate.

```bash
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

Initialize Beads in **your project**. Setup can commit files to Git.
If your team already uses Beads,
[join the existing project](https://beads.gascity.com/getting-started/sync-setup#cloning-to-a-new-computer).

```bash
cd your-project
bd init
```

By default, `bd init` creates or updates `AGENTS.md` and installs the Claude Code,
Codex and Cursor integrations. Use `--skip-agents` to skip agent setup or
`--stealth` to skip it and keep Beads files out of Git.

To install or refresh an integration, choose the command for your agent.

| Agent | Optional setup |
| --- | --- |
| Codex CLI | `bd setup codex` |
| Claude Code | `bd setup claude` |
| Factory.ai Droid | `bd setup factory` |

Use `bd setup --list` for other integrations. For a custom instructions file,
run `bd onboard` and paste the snippet into the file your agent reads.
See [Agent and IDE setup](docs/getting-started/ide-setup.md).

If your agent is not covered by `bd setup`, add this minimal `AGENTS.md` section:

```markdown
This project uses bd (beads) for issue tracking.

- Run `bd prime` for workflow context and command guidance.
- Use `bd ready`, `bd show <id>`, `bd update <id> --claim`, and `bd close <id>`.
- Use `bd remember "a project insight"` for durable project facts; keep per-operator preferences in your harness's own memory.
- Do not use markdown TODO lists for task tracking.
```

Ask your agent to run `bd ready`. A new project's queue starts empty.
Try the [Quick Start](https://beads.gascity.com/getting-started/quickstart)
to see how finishing a draft makes its review ready.

[Take the tour](https://beads.gascity.com/getting-started/tour) to split work
between agents or [practice a handoff](https://beads.gascity.com/getting-started/agents) across sessions.
The examples use Claude Code and work with any agent that can run `bd`.

## 🛠 Features

- **Ready work.** `bd ready` filters out blocked tasks. Agents can read the queue as JSON and claim work atomically.
- **Project memory.** Save decisions and discoveries for the next session.
- **Distributed tracking.** [Hash IDs](docs/core-concepts/hash-ids.md) let teams create issues independently. [Dolt](docs/core-concepts/sync-concepts.md) tracks changes so teammates can push and pull them between clones.
- **Graph links.** [Connect related issues](docs/core-concepts/graph-links.md), mark duplicates and follow reply threads.
- **Messaging.** [Delegate mail](docs/cli-reference/mail.md) to your agent's existing mail provider.
- **Compaction.** [Summarize old closed issues](docs/cli-reference/admin.md#bd-admin-compact) to save space.

## 📖 Essential Commands

| Command | Action |
| --- | --- |
| `bd ready` | List tasks with no open blockers. |
| `bd create "Title" -p 0` | Create a P0 task. |
| `bd update <id> --claim` | Atomically claim a task (sets assignee + in_progress). |
| `bd dep add <blocked> <blocker>` | Make the first task wait for the second. |
| `bd show <id>` | View task details. See [history](docs/cli-reference/history.md) for the audit trail. |
| `bd close <id>` | Mark a task complete. |
| `bd prime` | Print agent workflow context and persistent memories. |
| `bd remember "a project insight"` | Store project memory that `bd prime` injects later. |
| `bd recall a-project-insight` | Read that memory by its key. `bd remember` prints the key, or set your own with `--key`. |

For long threads, [show just the latest comments](docs/core-concepts/issues.md#reading-long-discussions).
See [memory keys and date filters](engdocs/cli-compatibility.md#memory-keys-and-date-filters)
for details on source builds.

## 🔗 Hierarchy & Workflow

- [Group work under an epic](docs/core-concepts/issues.md#hierarchical-issues).
  An epic like `bd-a3f8` can have a task `bd-a3f8.1` and a subtask `bd-a3f8.1.1`.
  [Blocking dependencies](docs/core-concepts/dependencies.md) control which work can start.
- [Preview a label rename](https://beads.gascity.com/core-concepts/labels#renaming-labels)
  with `bd label rename authn auth --dry-run`.
- [Count issues by metadata](https://beads.gascity.com/core-concepts/metadata#count-issues-by-metadata)
  with `bd count --metadata-field team=identity`.
- [Reuse a workflow](https://beads.gascity.com/workflows/formulas) across projects.
- Use `bd init --contributor` for a separate planning repository when working on a fork.
  See [routing](docs/multi-agent/routing.md) for contributor and maintainer roles.

## 📦 Installation

Homebrew is recommended on macOS and Linux.

```bash
brew install beads
```

Node.js users can install with npm instead.

```bash
npm install -g @beads/bd
```

See [Installation](https://beads.gascity.com/getting-started/installation) for other methods.

The install scripts verify release checksums.
For manual downloads, compare the archive with `checksums.txt` from the
[same release](https://github.com/gastownhall/beads/releases) before use.
See [credential safety](docs/reference/configuration.md#security-where-secrets-live)
and [Windows antivirus guidance](docs/reference/antivirus.md).

## 💾 Storage Modes

By default, `bd init` runs Dolt in-process with one writer at a time and
stores work in `.beads/embeddeddolt/`. For concurrent writers, `bd init --server` connects
to a Dolt SQL server. The default local server data directory is `.beads/dolt/`.

Teammates in separate clones see your changes after you run `bd dolt push`
and they run `bd dolt pull`. On a Git remote the database travels under
`refs/dolt/data`, separately from your code.
`.beads/issues.jsonl` is an export for viewers and interchange.
For a restorable database backup, use [`bd backup`](docs/cli-reference/backup.md).
See [team sync](https://beads.gascity.com/getting-started/sync-setup)
and [storage and backups](https://beads.gascity.com/architecture/dolt).

### Schema Version Guard

If `bd` reports a schema mismatch, stop and check `bd version` on every
machine using that database, including CI and agent shells. Older clients
can still write to some migrated databases. Keep them stopped. Agents
should report the refusal to the operator and leave the schema and consent
settings alone. See the [upgrade guide](https://beads.gascity.com/getting-started/upgrading).

## 🔌 HTTP Backend (experimental)

A workspace can also talk to a remote `bd serve` over HTTP instead of opening
a local Dolt database — useful for a thin client against a shared server, or
for embedding beads in another program as a library.

```bash
bd connect https://bd.example.com --expect-project-id my-project
bd ready --json
bd connect --clear
```

See [`bd connect`](https://beads.gascity.com/cli-reference/connect)
for project identity, authentication and loopback examples. Use complete issue IDs
over HTTP. See [HTTP compatibility on main](engdocs/cli-compatibility.md#http-compatibility-credentials-timeouts-and-sdk-details)
for implementation details.

## 🧹 Compacting Claude Rules

`bd rules audit` scans `.claude/rules/*.md` for contradictions and
near-duplicates. `bd rules compact` merges related rules into one composite.
Preview the changes first.

```bash
bd rules compact --auto
```

Review the preview before applying with `bd rules compact --auto --force`. A composite keeps only the
`**Do:**` and `**Don't:**` lines of its sources, and the preview lists every
other line it drops. Applying writes the composite, copies each source to
`<name>.md.backup`, then deletes the sources. It refuses a group whose
composite or backup path already exists. To undo a merge, delete the composite
and rename each `<name>.md.backup` back to `<name>.md`.

## 🔁 GitHub Issues Sync

`bd github sync` uses `github.owner` and `github.repo` to select a repository.
If a former repository name has been reused, relink affected issues before
pulling to avoid duplicates. Review [how sync handles renames and transfers](engdocs/cli-compatibility.md#how-sync-handles-multiple-repositories-renames-and-transfers)
before changing either setting.

## 🌐 Community Tools

Browse [community tools](docs/community-tools.md) for UIs and extensions
or explore [related projects](docs/related-projects.md).

## 🚀 Git-Free Usage

You can use Beads in a directory without Git. Start in your project directory.

```bash
export BEADS_DIR="$PWD/.beads"
bd init --quiet --stealth
bd create "Fix auth bug" -p 1 -t bug
bd ready
bd prime
```

Use the ID from `bd ready` with `bd update <id> --claim` and `bd close <id>`.

`BEADS_DIR` tells `bd` where to store issues. Outside a Git repository,
1.4.0 can warn that it couldn't update Git's exclude file. You can still
work with the local database. `--stealth` skips Git hooks and sets
`no-git-ops: true`. To disable Dolt network sync too, set `dolt.local-only: true`.

## Learn more

- [Copilot CLI](docs/integrations/copilot-cli.md) · [Copilot in VS Code](docs/integrations/github-copilot.md) · [Protected branches](docs/reference/protected-branches.md)
- [Troubleshooting](https://beads.gascity.com/reference/troubleshooting) and [FAQ](https://beads.gascity.com/reference/faq)
- [CLI compatibility on main](engdocs/cli-compatibility.md) covers date filters, credentials, HTTP and GitHub sync.
- [Contributing](CONTRIBUTING.md) · [Contributor agent instructions](AGENTS.md) · [Roadmap](ROADMAP.md) · [Articles](ARTICLES.md)
- [Ask DeepWiki](https://deepwiki.com/gastownhall/beads)
