# bd - Beads

When you direct several coding agents, how do you keep them from picking
the same task or starting a review before the draft is ready?

Beads (`bd`) is a self-hosted issue tracker for you and your agents.
Each issue is a **bead**. Link beads to show what has to finish first.
Agents can claim ready work and leave notes that survive a new chat.

[![License](https://img.shields.io/github/license/gastownhall/beads)](LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/steveyegge/beads)](https://goreportcard.com/report/github.com/steveyegge/beads)
[![Release](https://img.shields.io/github/v/release/gastownhall/beads)](https://github.com/gastownhall/beads/releases)
[![npm version](https://img.shields.io/npm/v/@beads/bd)](https://www.npmjs.com/package/@beads/bd)
[![PyPI](https://img.shields.io/pypi/v/beads-mcp)](https://pypi.org/project/beads-mcp/)

[Beads 1.4.0 release notes](https://github.com/gastownhall/beads/releases/tag/v1.4.0) · [Documentation](https://beads.gascity.com/) · [Quick Start](https://beads.gascity.com/getting-started/quickstart) · [CLI reference](https://beads.gascity.com/cli-reference/index) · [Upgrading](https://beads.gascity.com/getting-started/upgrading)

> [!WARNING]
> **Upgrading from 1.3.x or earlier?** Back up outside `.beads/` with your
> current `bd` **before installing 1.4**. Even reads and exports can be
> refused until you migrate. Running `bd migrate schema` gives consent
> without a prompt. Only a backup can take you back.
> [Choose the right upgrade steps for your database](https://beads.gascity.com/getting-started/upgrading).

## ⚡ Quick Start

These examples use the latest stable release, Beads 1.4.0.
Install the CLI once. On macOS or Linux, run `brew install beads`.
For npm, run `npm install -g @beads/bd`. For Windows, FreeBSD or the install script, see
[Installation](https://beads.gascity.com/getting-started/installation).

Try this in a new Git repository using Bash or Zsh. Setup installs Git
hooks and can commit files. If your team already
uses Beads, [join their project](https://beads.gascity.com/getting-started/sync-setup)
instead.

```bash
bd init --non-interactive
draft=$(bd create "Draft the README" --silent)
review=$(bd create "Review the README" --silent)
bd dep add "$review" "$draft"
bd ready
```

Only **Draft the README** should appear. `--silent` returns each new issue's
ID. Putting the review ID first in `bd dep add` makes it wait for the draft.
Claim the draft, then imagine you've finished it and close the issue.

```bash
bd update "$draft" --claim
bd close "$draft" --reason "Draft ready for review"
bd ready
```

Now **Review the README** is ready. Open a new shell in this repository
and run `bd ready` again to see the same issue.

`bd init` uses [Dolt](https://github.com/dolthub/dolt), a local database
that keeps a history of changes. For a private
trial in a shared project, start with `bd init --stealth`. See
[Agent and IDE setup](https://beads.gascity.com/getting-started/ide-setup)
for `bd setup --list`, individual integrations and `bd onboard`.

## Working with an agent

[Take the tour](https://beads.gascity.com/getting-started/tour) to turn the
draft into a real README. Assign the review, then let two agents choose
their own tasks. The examples use Claude Code and work with any agent
that can run `bd`.

For a shorter handoff exercise instead, ask your agent in the demo project.

> Find the ready issue, claim it and leave a note about what you would
> check first in a README review. Leave the issue open so we can resume in a new session.

Start a new session and ask for the issue and its next step. Follow
[the agent workflow](https://beads.gascity.com/getting-started/agents)
to see the commands, including what to do if a claim fails.

## 📖 Essential Commands

| Command | When to use it |
| --- | --- |
| `bd prime` | Start a session with project memories and workflow guidance. |
| `bd ready --json` | Find ready work in a format an agent can parse. |
| `bd ready --explain` | See which issues are blocked and why. |
| `bd show <id> --comments-tail 3` | Read the latest three comments in text output. |
| `bd update <id> --claim` | Assign the issue to yourself and mark it in progress in one operation. |
| `bd dep add <blocked> <blocker>` | Make the first issue wait for the second. |
| `bd close <id> --reason "Fixed"` | Record the outcome and release dependents. |
| `bd remember "Run make check before pushing"` | Save a project fact for later sessions. |

## Organize a project

- Group work under an epic with `bd create "Design login" --parent <epic-id>`.
  A [dependency](https://beads.gascity.com/core-concepts/dependencies) controls which work can start.
- [Preview a label rename](https://beads.gascity.com/core-concepts/labels#renaming-labels)
  with `bd label rename authn auth --dry-run`.
- [Count issues by metadata](https://beads.gascity.com/core-concepts/metadata#count-issues-by-metadata)
  with `bd count --metadata-field team=identity`.
- [Reuse a workflow](https://beads.gascity.com/workflows/formulas) across projects.
- Use `bd init --contributor` for a separate planning repository when working on a fork.

## 📦 Installation

[Install Beads](https://beads.gascity.com/getting-started/installation) on macOS,
Linux, Windows or FreeBSD. The install scripts verify release checksums.
For manual downloads, compare the archive with `checksums.txt` from the
[same release](https://github.com/gastownhall/beads/releases) before use.

## 💾 Storage Modes

By default, `bd init` runs Dolt in-process and stores work in
`.beads/embeddeddolt/`. For concurrent writers, `bd init --server` connects
to a Dolt SQL server. The default local server data directory is `.beads/dolt/`.

Teammates in separate clones see your changes after you run `bd dolt push`
and they run `bd dolt pull`. On a Git remote the database travels under
`refs/dolt/data`, separately from your code.
`.beads/issues.jsonl` is an export for viewers and interchange.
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
for project identity, authentication and loopback examples.

## 🧹 Compacting Claude Rules

`bd rules audit` scans `.claude/rules/*.md` for contradictions and
near-duplicates. `bd rules compact` merges related rules into one composite.

```bash
bd rules compact --auto           # Preview: composite, dropped lines, backups, deletes
```

Review the preview before applying with `bd rules compact --auto --force`. A composite keeps only the
`**Do:**` and `**Don't:**` lines of its sources, and the preview lists every
other line it drops. Applying writes the composite, copies each source to
`<name>.md.backup`, then deletes the sources. It refuses a group whose
composite or backup path already exists. To undo a merge, delete the composite
and rename each `<name>.md.backup` back to `<name>.md`.

## 🔁 GitHub Issues Sync

`bd github sync` uses `github.owner` and `github.repo` to select a repository.
Review [how sync handles renames and transfers](engdocs/cli-compatibility.md#how-sync-handles-multiple-repositories-renames-and-transfers)
before changing either setting.

## 🌐 Community Tools

Browse [community tools](docs/community-tools.md) for UIs and extensions
or explore [related projects](docs/related-projects.md).

## 🚀 Git-Free Usage

Beads works without git. The Dolt database is the storage backend — git
integration (hooks, repo discovery, identity) is optional.

```bash
# Initialize without git
export BEADS_DIR="$PWD/.beads"
bd init --non-interactive --stealth

id=$(bd create "Fix auth bug" -p 1 -t bug --silent)
bd ready --json
bd update "$id" --claim
bd prime
bd close "$id" --reason "Fixed"
```

`BEADS_DIR` tells bd where to put the `.beads/` database directory,
bypassing git repo discovery. `--stealth` sets `no-git-ops: true` in
config, disabling bd's own git hook installation and git commands. It
does not stop Dolt network sync. Set `dolt.local-only: true` for that.

## Learn more

- [Troubleshooting](https://beads.gascity.com/reference/troubleshooting) and [FAQ](https://beads.gascity.com/reference/faq)
- [CLI compatibility on main](engdocs/cli-compatibility.md) covers date filters, credentials, HTTP and GitHub sync.
- [Contributing](CONTRIBUTING.md) · [Contributor agent instructions](AGENTS.md) · [Roadmap](ROADMAP.md) · [Articles](ARTICLES.md)
