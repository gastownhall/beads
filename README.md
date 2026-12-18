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

```bash
# Install beads CLI (system-wide - don't clone this repo into your project)
brew install beads

# Initialize in YOUR project
cd your-project
bd init

# Optional: refresh or install richer instructions for your agent
bd setup codex    # Codex CLI - installs skill, AGENTS.md guidance, and hooks
bd setup claude   # Claude Code - installs hooks/settings
bd setup factory  # Factory.ai Droid - creates/updates AGENTS.md
```

**Note:** Beads is a CLI tool you install once and use everywhere. You don't need to clone this repository into your project.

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
* **Zero Conflict:** Hash-based IDs (`bd-a1b2`) prevent merge collisions in multi-agent/multi-branch workflows.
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
| `bd recall a-project-insight` | Recall the memory using the key printed by `bd remember`. |

On `main`, date flags such as `--defer`, `--due`, `bd defer --until` and `--created-after`
take compact durations from now (`+6h`, `-1d`), natural language (`tomorrow`,
`next monday`) or an absolute time: `YYYY-MM-DD`, `YYYY-MM-DD[T| ]HH:MM`,
`YYYY-MM-DD[T| ]HH:MM:SS[.fff]` (a space or a `T` before the time; optional
fractional seconds), or RFC3339 with `Z` or an offset (`2025-01-15T10:00:00Z`,
`2025-01-15T10:00:00-05:00`). Only the RFC3339 form takes a zone; times
without one are local. `bd query` date filters take the same forms, except
that a duration is unsigned and counts back from now (`updated>7d` means
updated in the last 7 days). Any other input that starts with a dashed date
(`2025-1-15`, `01-15-2025`, `2025-01-15 10:00 PM`) is rejected.

## 🔗 Hierarchy & Workflow

Beads supports hierarchical IDs for epics:

* `bd-a3f8` (Epic)
* `bd-a3f8.1` (Task)
* `bd-a3f8.1.1` (Sub-task)

In 1.4.0, plain `bd defer` leaves a parent's children visible.
Deferring a parent to a date (`bd defer --until`) hides its direct children from `bd ready` too.
`bd ready --include-deferred` lists those children again; the deferred parent
itself still stays out of the listing. Once a dated deferral's date passes, the
next `bd ready` returns the parent to open, and its children with it. A read
that cannot write that change, such as `bd --readonly ready`, keeps the
children hidden until a writable read has woken the parent.

**Stealth Mode:** Run `bd init --stealth` to use Beads locally without committing files to the main repo. Perfect for personal use on shared projects. See [Git-Free Usage](#-git-free-usage) below.

**Contributor vs Maintainer:** When working on open-source projects:

* **Contributors** (forked repos): Run `bd init --contributor` to route planning issues to a separate repo (e.g., `~/.beads-planning`). Keeps experimental work out of PRs.
* **Maintainers** (write access): Beads auto-detects maintainer role via SSH URLs or HTTPS with credentials. Only need `git config beads.role maintainer` if using GitHub HTTPS without credentials but you have write access.

## 📦 Installation

Choose one method.

```bash
brew install beads           # macOS / Linux (recommended)
npm install -g @beads/bd     # Node.js users
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

**Other methods:** [go install](docs/getting-started/installation.md#go-install-and-build-dependencies) | [from source](docs/getting-started/installation.md#build-dependencies-contributors-only) | [Windows](docs/getting-started/installation.md#windows-11) | [Arch AUR](docs/getting-started/installation.md#linux)

**Requirements:** macOS, Linux, Windows, or FreeBSD. See [docs/getting-started/installation.md](docs/getting-started/installation.md) for complete installation guide.

**Upgrading?** Back up the database with your current `bd` before installing
1.4.0. An issue export cannot restore it. Running `bd migrate schema` grants
consent to a one-way migration. For a shared remote, only one clone migrates
and pushes. See the full
[upgrade guide](https://beads.gascity.com/getting-started/upgrading)
or [docs/getting-started/installation.md](docs/getting-started/installation.md#updating-bd).

### Security And Verification

Command and credential-target settings must come from your shell environment or
user configuration, not `.beads/.env`. See [where secrets live](docs/reference/configuration.md#security-where-secrets-live)
and [workspace settings on main](engdocs/cli-compatibility.md#workspace-settings-credentials-and-platform-specific-verification).

Before trusting any downloaded binary, verify its checksum against the release `checksums.txt`.

The install scripts verify release checksums before install. For manual installs, do this verification yourself before first run.

On macOS, `scripts/install.sh` preserves the downloaded signature by default. Local ad-hoc re-signing is explicit opt-in via `BEADS_INSTALL_RESIGN_MACOS=1`.

See [docs/reference/antivirus.md](docs/reference/antivirus.md) for Windows AV false-positive guidance and verification workflow.

## 💾 Storage Modes

Beads uses [Dolt](https://github.com/dolthub/dolt) as its database. Two modes:

- **Embedded (default)** — `bd init`. Dolt runs in-process, data lives in
  `.beads/embeddeddolt/`, single writer. Recommended for most users.
- **Server** — `bd init --server`. Connects to an external `dolt sql-server`
  for multiple concurrent writers; data lives in `.beads/dolt/`.

Cross-machine sync uses `bd dolt push` / `bd dolt pull` against
`refs/dolt/data` on your git remote; `.beads/issues.jsonl` is an export for
viewers and interchange, not the source of truth or a backup. Back up and
migrate between modes with `bd backup`; reclaim space with `bd prune` /
`bd purge`.

Full detail — connection flags, sockets, maintenance, backup, and migration —
in the [Dolt backend guide](docs/architecture/dolt.md).

### Schema Version Guard

**Beads 1.4.0:** Stop old clients before migration. Older proxied clients can
still write to a migrated database. The guard described below covers `main`.

`bd` checks the database schema version at open time. If the database has been
migrated by a newer binary and an older binary tries to open it, `bd` exits
with an actionable error rather than issuing queries that fail with cryptic SQL
errors:

````
schema version mismatch: database is at v45, binary knows up to v42 (3 migrations ahead)

  Your bd binary is stale. Queries for dropped or renamed columns will fail
  with cryptic SQL errors (e.g. "column X could not be found in any table in scope").

  Rebuild from main:
    CGO_ENABLED=0 go build -tags gms_pure_go ./cmd/bd

  Or install the latest release:
    CGO_ENABLED=0 go install -tags gms_pure_go github.com/steveyegge/beads/cmd/bd@latest

  To proceed despite the risk (some read commands may still work):
    BD_IGNORE_SCHEMA_SKEW=1 bd <command>
    bd --ignore-schema-skew <command>
````

**When this fires:** only when the database schema is *ahead* of the binary
(a newer binary migrated the database; this binary doesn't know those
migrations). Upgrading an older schema requires consent in 1.4.0.
The check runs whenever a store opens: embedded, server mode,
a proxied-server workspace, and `bd serve` at startup. A `bd serve` that was
already running when a newer `bd` migrated the database keeps serving until it
is restarted, and proxied `--dry-run`/`--inspect` previews don't check, so
restart long-running servers after migrating with a newer `bd`.

**Escape hatch:** `BD_IGNORE_SCHEMA_SKEW=1` (or `--ignore-schema-skew`) bypasses
the guard with a warning on stderr. Use this only if you know the forward
migrations are additive and safe for your specific workload.

## 🔌 HTTP Backend (experimental)

In Beads 1.4.0, you can work with issues on another machine without running
Dolt locally. The host runs [`bd serve`](docs/cli-reference/serve.md) with
Dolt in server mode. Use HTTPS for remote connections.

Run [`bd connect <url>`](docs/cli-reference/connect.md) in your workspace,
then `bd ready` to see the server's queue. `bd connect --clear` switches back.

See [HTTP setup, credentials and command limitations](engdocs/cli-compatibility.md#http-compatibility-credentials-timeouts-and-sdk-details).

## 🧹 Compacting Claude Rules

`bd rules audit` scans `.claude/rules/*.md` for contradictions and
near-duplicates; `bd rules compact` merges related rules into one composite.

```bash
bd rules compact --auto           # Preview: composite, dropped lines, backups, deletes
bd rules compact --auto --force   # Apply
```

Compact only previews unless you pass `--force`. A composite keeps only the
`**Do:**` and `**Don't:**` lines of its sources, and the preview lists every
other line it drops. Applying writes the composite, copies each source to
`<name>.md.backup`, then deletes the sources; it refuses a group whose
composite or backup path already exists. To undo a merge, delete the composite
and rename each `<name>.md.backup` back to `<name>.md`.

## 🔁 GitHub Issues Sync

Beads 1.4.0 syncs one GitHub repository at a time. **Sync runs both ways by
default**, so it can publish local issues to GitHub.

[Configure the repository and token](docs/reference/configuration.md#github),
then preview changes with `bd github sync --dry-run`. Run `bd github sync`
to apply them, or `bd github sync --pull-only` to import without publishing.

See [sync options](docs/cli-reference/github.md#bd-github-sync) and
[how sync handles multiple repositories, renames and transfers](engdocs/cli-compatibility.md#how-sync-handles-multiple-repositories-renames-and-transfers).

## 🌐 Community Tools

See [docs/community-tools.md](docs/community-tools.md) for a curated list of community-built UIs, extensions, and integrations—including terminal interfaces, web UIs, editor extensions, and native apps.

See [docs/related-projects.md](docs/related-projects.md) for adjacent or complementary projects that solve different problems in the same neighborhood.

## 🚀 Git-Free Usage

Beads works without git. The Dolt database is the storage backend — git
integration (hooks, repo discovery, identity) is optional.

```bash
# Initialize without git
export BEADS_DIR=/path/to/your/project/.beads
bd init --quiet --stealth

# All core commands work without a Git repository
bd create "Fix auth bug" -p 1 -t bug
bd ready --json
bd update bd-a1b2 --claim
bd prime
bd close bd-a1b2 --reason "Fixed"
```

`BEADS_DIR` tells bd where to put the `.beads/` database directory.
`--stealth` skips Git hook installation and sets `no-git-ops: true` so
`bd prime` omits Git steps from its session-close instructions. bd may
still call Git to check for a repository or user identity. To stop Dolt
network sync, set `dolt.local-only: true`.

This is useful for:
- **Non-git VCS** (Sapling, Jujutsu, Piper) — no `.git/` directory needed
- **Monorepos** — point `BEADS_DIR` at a specific subdirectory
- **CI/CD** — isolated task tracking without repo-level side effects
- **Evaluation/testing** — ephemeral databases in `/tmp`

## 📝 Documentation

* [Documentation site](https://beads.gascity.com/) | [Installing](docs/getting-started/installation.md) | [Sync Concepts](docs/core-concepts/sync-concepts.md) | [Agent Setup](docs/getting-started/ide-setup.md) | [Copilot CLI Setup](docs/integrations/copilot-cli.md) | [Copilot VS Code MCP](docs/integrations/github-copilot.md) | [Articles](ARTICLES.md) | [Sync Branch Mode](docs/reference/protected-branches.md) | [Troubleshooting](docs/reference/troubleshooting.md) | [FAQ](docs/reference/faq.md)
* Contributing: [CONTRIBUTING.md](CONTRIBUTING.md) (Bazel builds and tests beads: install [Bazelisk](https://github.com/bazelbuild/bazelisk), then `make test`) | [Roadmap](ROADMAP.md) | [Contributor agent instructions](AGENTS.md)
* [![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/gastownhall/beads)
