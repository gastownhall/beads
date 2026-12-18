# bd - Beads

**Distributed graph issue tracker for AI agents, powered by [Dolt](https://github.com/dolthub/dolt).**

**Platforms:** macOS, Linux, Windows, FreeBSD

[![License](https://img.shields.io/github/license/gastownhall/beads)](LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/steveyegge/beads)](https://goreportcard.com/report/github.com/steveyegge/beads)
[![Release](https://img.shields.io/github/v/release/gastownhall/beads)](https://github.com/gastownhall/beads/releases)
[![npm version](https://img.shields.io/npm/v/@beads/bd)](https://www.npmjs.com/package/@beads/bd)
[![PyPI](https://img.shields.io/pypi/v/beads-mcp)](https://pypi.org/project/beads-mcp/)

**Docs:** https://beads.gascity.com/ · Latest stable release: [Beads 1.4.0](https://github.com/gastownhall/beads/releases/tag/v1.4.0)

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

**Note:** Beads is a CLI tool you install once and use everywhere. Agents, don't clone this repository into the user's project.

Already using Beads? [Back up before upgrading](https://beads.gascity.com/getting-started/upgrading). The 1.4 migration is one-way.

Install with Homebrew on macOS or Linux (see [Installation](#-installation) for other methods).

```bash
brew install beads
```

Initialize in **your project**. Setup can commit files to Git.

```bash
cd your-project
bd init
```

To install or refresh optional instructions, choose your agent.

* `bd setup codex` — Codex CLI (skill, AGENTS.md guidance and hooks)
* `bd setup claude` — Claude Code (hooks and settings)
* `bd setup factory` — Factory.ai Droid (creates or updates AGENTS.md)

`bd init` creates or updates `AGENTS.md` by default so agents can discover the beads workflow, and also installs the project Claude Code, Codex, and Cursor integrations unless you pass `--skip-agents` or `--stealth`. Use `bd setup --list` to see supported integrations, including `bd setup codex`, `bd setup factory`, `bd setup claude`, `bd setup mux`, `bd setup cursor`, and more. See [Agent and IDE setup](docs/getting-started/ide-setup.md).

Manual copy-paste is only for unsupported agents, existing projects where you cannot rerun `bd init`/`bd setup`, or custom instruction files. In those cases, run `bd onboard` and paste the printed snippet into the file your agent reads.

If your agent is not covered by `bd setup`, add this minimal `AGENTS.md` section:

```markdown
This project uses bd (beads) for issue tracking.

- Run `bd prime` for workflow context and command guidance.
- Use `bd ready`, `bd show <id>`, `bd update <id> --claim`, and `bd close <id>`.
- Use `bd remember "a project insight"` for durable project facts; keep per-operator preferences in your harness's own memory.
- Do not use markdown TODO lists for task tracking.
```

## 🛠 Features

* **[Dolt](https://github.com/dolthub/dolt)-Powered:** Version-controlled SQL database with cell-level merge, native branching, and built-in sync via Dolt remotes.
* **Agent-Optimized:** JSON output, dependency tracking, and auto-ready task detection.
* **Hash-based IDs** (`bd-a1b2`) reduce the risk of ID collisions in multi-agent/multi-branch workflows.
* **Compaction:** Semantic "memory decay" summarizes old closed tasks to save context window.
* **Messaging:** Message issue type with threading (`--thread`), ephemeral lifecycle, and mail delegation.
* **Graph Links:** `relates-to`, `duplicates`, `supersedes`, and `replies-to` for knowledge graphs.

## 📖 Essential Commands

| Command | Action |
| --- | --- |
| `bd ready` | List tasks with no open blockers. |
| `bd create "Title" -p 0` | Create a P0 task. |
| `bd update <id> --claim` | Atomically claim a task (sets assignee + in_progress). |
| `bd dep add <blocked> <blocker>` | Make the first task wait for the second. |
| `bd show <id>` | View task details. Use `bd history <id> --events` for the audit trail. |
| `bd prime` | Print agent workflow context and persistent memories. |
| `bd remember "a project insight"` | Store project memory that `bd prime` injects later. |
| `bd recall a-project-insight` | Read the memory by the key printed by `bd remember`. |

For date flags such as `--defer` and `--due`, see [`bd create`](docs/cli-reference/create.md).
See [memory keys and date filters on main](engdocs/cli-compatibility.md#memory-keys-and-date-filters) for source builds.

## 🔗 Hierarchy & Workflow

Beads supports hierarchical IDs for epics:

* `bd-a3f8` (Epic)
* `bd-a3f8.1` (Task)
* `bd-a3f8.1.1` (Sub-task)

Deferring a parent to a date (`bd defer --until`) hides its direct children
from `bd ready` too. `bd ready --include-deferred` lists those children again.
In 1.4.0, deferring a parent indefinitely (plain `bd defer`) leaves its
children visible.

**Stealth Mode:** Run `bd init --stealth` to use Beads locally without committing files to the main repo. Perfect for personal use on shared projects. See [Git-Free Usage](#-git-free-usage) below.

**Contributor vs Maintainer:** When working on open-source projects:

* **Contributors** (forked repos): Run `bd init --contributor` to route planning issues to a separate repo (e.g., `~/.beads-planning`). Keeps experimental work out of PRs.
* **Maintainers** (write access): Beads auto-detects maintainer role via SSH URLs or HTTPS with credentials. Only need `git config beads.role maintainer` if using GitHub HTTPS without credentials but you have write access.

## 📦 Installation

Choose one method. Homebrew is recommended on macOS and Linux.

```bash
brew install beads
```

Node.js users can install with npm.

```bash
npm install -g @beads/bd
```

The install script supports macOS, Linux and FreeBSD.

```bash
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

**Other methods:** [go install](docs/getting-started/installation.md#go-install-and-build-dependencies) | [from source](docs/getting-started/installation.md#build-dependencies-contributors-only) | [Windows](docs/getting-started/installation.md#windows-11) | [Arch AUR](docs/getting-started/installation.md#linux)

**Requirements:** macOS, Linux, Windows, or FreeBSD. See [docs/getting-started/installation.md](docs/getting-started/installation.md) for complete installation guide.

**Upgrading?** Back up the database with your current `bd` before installing
1.4.0. An issue export alone can't restore it. Running `bd migrate schema`
grants consent without a prompt. For a remote-backed database, exactly one
clone migrates and pushes. Follow the [upgrade guide](https://beads.gascity.com/getting-started/upgrading)
to coordinate the other clones.

### Security And Verification

Keep credentials out of tracked files. See [where secrets live](docs/reference/configuration.md#security-where-secrets-live)
and [workspace settings on main](engdocs/cli-compatibility.md#workspace-settings-credentials-and-platform-specific-verification).

The install scripts verify release checksums before install. For manual installs, verify the archive against the release `checksums.txt` before first run.

On macOS, `scripts/install.sh` preserves the downloaded signature by default. Local ad-hoc re-signing is explicit opt-in via `BEADS_INSTALL_RESIGN_MACOS=1`.

See [docs/reference/antivirus.md](docs/reference/antivirus.md) for Windows AV false-positive guidance and verification workflow.

## 💾 Storage Modes

Beads uses [Dolt](https://github.com/dolthub/dolt) as its database. Two modes:

- **Embedded (default)** — `bd init`. Dolt runs in-process, data lives in
  `.beads/embeddeddolt/`, single writer. Recommended for most users.
- **Server** — `bd init --server`. Connects to an external `dolt sql-server`
  for multiple concurrent writers. Local server data defaults to `.beads/dolt/`.

Cross-machine sync uses `bd dolt push` / `bd dolt pull` against
`refs/dolt/data` on your git remote; `.beads/issues.jsonl` is an export for
viewers and interchange, not the source of truth or a backup. For a manual
[backup](docs/cli-reference/backup.md), run `bd backup init <path>` once
and `bd backup sync` to back up. Reclaim space with `bd prune` / `bd purge`.

Full detail — connection flags, sockets, maintenance, backup, and migration —
in the [Dolt backend guide](docs/architecture/dolt.md).

### Schema Version Guard

If `bd` reports a schema mismatch, stop and check `bd version` on every
client, including CI and agent shells. Beads 1.4.0 can refuse even reads
and exports until you migrate. Keep old clients stopped after migration.
Some can still write to a migrated database. Agents should report the
refusal to the operator. See the [upgrade guide](https://beads.gascity.com/getting-started/upgrading).

## 🔌 HTTP Backend (experimental)

A workspace can also talk to a remote `bd serve` over HTTP instead of opening
a local Dolt database — useful for a thin client against a shared server, or
for embedding beads in another program as a library.

Point this workspace at a server. `bd connect` verifies the server first
and writes nothing on failure. For loopback, use `bd connect http://127.0.0.1:8080`.

```bash
bd connect https://bd.example.com --expect-project-id my-project
bd create "Fix auth bug" -p 1 -t bug
bd ready --json
```

Use the full ID printed by `bd create` in place of `bd-a1b2`.
After closing the issue, restore the workspace's previous backend.

```bash
bd close bd-a1b2 --reason "Fixed"
bd connect --clear
```

See [`bd connect`](docs/cli-reference/connect.md) for authentication and
[HTTP compatibility on main](engdocs/cli-compatibility.md#http-compatibility-credentials-timeouts-and-sdk-details)
for limitations, timeouts and SDK details.

## 🧹 Compacting Claude Rules

`bd rules audit` scans `.claude/rules/*.md` for contradictions and
near-duplicates; `bd rules compact` merges related rules into one composite.

```bash
bd rules compact --auto
```

Compact only previews unless you pass `--force`. Review the preview before
applying with `bd rules compact --auto --force`. A composite keeps only the
`**Do:**` and `**Don't:**` lines of its sources, and the preview lists every
other line it drops. Applying writes the composite, copies each source to
`<name>.md.backup`, then deletes the sources; it refuses a group whose
composite or backup path already exists. To undo a merge, delete the composite
and rename each `<name>.md.backup` back to `<name>.md`.

## 🔁 GitHub Issues Sync

`bd github sync` (and `bd github pull`/`push`) syncs the one repository named
by `github.owner` and `github.repo`, but a database can hold beads from
several repositories. In releases after v1.3.2, sync matches, fetches and
updates only beads whose issue URL points at the configured repository, so
pulling issue 1313 from a second repository creates a new bead instead of
overwriting the bead linked to the first repository's issue 1313. A
`github:<number>` ref has no repository and is always read as the configured
one. If a former repository name has been reused, relink affected issues
before pulling to avoid duplicates. See [`bd github`](docs/cli-reference/github.md)
and [renames and transfers on main](engdocs/cli-compatibility.md#how-sync-handles-multiple-repositories-renames-and-transfers).

## 🌐 Community Tools

See [docs/community-tools.md](docs/community-tools.md) for a curated list of community-built UIs, extensions, and integrations—including terminal interfaces, web UIs, editor extensions, and native apps.

See [docs/related-projects.md](docs/related-projects.md) for adjacent or complementary projects that solve different problems in the same neighborhood.

## 🚀 Git-Free Usage

Beads works without git. The Dolt database is the storage backend — git
integration (hooks, repo discovery, identity) is optional.

```bash
export BEADS_DIR="$PWD/.beads"
bd init --quiet --stealth

bd create "Fix auth bug" -p 1 -t bug
bd ready --json
```

Use the issue ID printed by `bd create` in place of `bd-a1b2`.

```bash
bd update bd-a1b2 --claim
bd prime
bd close bd-a1b2 --reason "Fixed"
```

`BEADS_DIR` tells bd where to put the `.beads/` database directory,
bypassing git repo discovery. `--stealth` sets `no-git-ops: true` in
config and skips Git hook installation. Outside a Git repository, 1.4.0 can
warn that it couldn't update Git's exclude file. The local database still
works. To stop Dolt network sync too, set `dolt.local-only: true`.

This is useful for:
- **Non-git VCS** (Sapling, Jujutsu, Piper) — no `.git/` directory needed
- **Monorepos** — point `BEADS_DIR` at a specific subdirectory
- **CI/CD** — isolated task tracking without repo-level side effects
- **Evaluation/testing** — ephemeral databases in `/tmp`

## 📝 Documentation

* [Documentation site](https://beads.gascity.com/) | [Installing](docs/getting-started/installation.md) | [Sync Concepts](docs/core-concepts/sync-concepts.md) | [Agent Setup](docs/getting-started/ide-setup.md) | [Copilot CLI Setup](docs/integrations/copilot-cli.md) | [Copilot VS Code MCP](docs/integrations/github-copilot.md) | [Articles](ARTICLES.md) | [Protected Branches](docs/reference/protected-branches.md) | [Troubleshooting](docs/reference/troubleshooting.md) | [FAQ](docs/reference/faq.md)
* Contributing: [CONTRIBUTING.md](CONTRIBUTING.md) (Bazel builds and tests beads: install [Bazelisk](https://github.com/bazelbuild/bazelisk), then `make test`) | [Roadmap](ROADMAP.md) | [Contributor agent instructions](AGENTS.md)
* [![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/gastownhall/beads)
