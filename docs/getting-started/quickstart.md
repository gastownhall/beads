---
title: Quick Start
description: Initialize beads, create issues with dependencies, find ready work, and sync with your team in a few minutes
---

Get up and running with Beads in a few minutes. For your first run, follow the steps through [Work the queue](#work-the-queue). The examples use a README draft and review. You don't need to write a file.

## Why Beads?

Flat issue trackers (GitHub Issues, Jira, etc.) show you a list of open items. You pick one. But if that item depends on something else that isn't done yet, you've wasted time. Multiply this across a team of AI agents and humans, and you get thrashing.

Beads tracks **dependencies between issues** and computes a **ready queue** — only items with no active blockers appear. Here's the difference:

**Flat tracker (GitHub Issues):**
```
Open issues: Draft the README, Review the README
→ An agent picks "Review the README" and gets stuck immediately
```

**Beads:**
```text
$ bd ready
○ beads-demo-331 P2 Draft the README

$ bd ready --explain --json | jq '.blocked[0] | {id, title, blocked_by}'
{
  "id": "beads-demo-998",
  "title": "Review the README",
  "blocked_by": [
    {
      "id": "beads-demo-331",
      "priority": 2,
      "status": "open",
      "title": "Draft the README"
    }
  ]
}
```

The review waits until the draft is closed. The `jq` command selects three fields from the JSON output. You can also run `bd ready --explain` on its own.

## Installation

On macOS or Linux with Homebrew, run `brew install beads`. See [the full installation guide](/getting-started/installation) for other options. If you already use Beads, [back up before upgrading](/getting-started/upgrading).

**Developing in a clone of this repository:** use `make install` so the binary gets correct build metadata and a consistent install path. Avoid ad-hoc `go build` / `go install` without the Makefile unless you know what you are doing — see the repository `README` and `AGENTS.md`.

```bash
bd --help
```

## Initialize

For this example, start in a new Git repository. `bd init` can commit hooks and agent instructions.

```bash
git init beads-demo
cd beads-demo
bd init
```

Press **Enter** for both defaults. You're working in your own repository and don't need a separate issue export.

```text
Contributing to someone else's repo? [y/N]:
Enable auto-export? [y/N]:
```

Look for `✓ bd initialized successfully!` and `Mode: embedded`. Dolt is a database that keeps a history of changes. “No Dolt remote configured” means your work stays on this computer.

The wizard will:
- Create `.beads/` directory and embedded Dolt database
- **Prompt for your role** (maintainer or contributor) unless a flag is provided
- Install agent instructions (skip with `--skip-agents`)
- Install git hooks (skip with `--skip-hooks`)

Notes:
- Dolt is the default (and only) storage backend. Data is stored in `.beads/embeddeddolt/`.
- By default, Dolt runs in **embedded mode** (in-process, no server needed).
- For multi-writer setups, use `bd init --server` to connect to a `dolt sql-server` instead.
- To import issues from an older installation, run `bd init --from-jsonl`.

For other setups, `bd init --contributor` starts the fork wizard and `bd init --team` starts the team wizard. Use `bd init --non-interactive` for automation.

### Role configuration

During `bd init`, you'll be asked: "Contributing to someone else's repo? [y/N]"

- Answer **Y** if you're contributing to a fork (runs contributor wizard)
- Answer **N** if you're the maintainer or have push access

This sets `git config beads.role` which determines how beads routes issues:

| Role | Use case | Issue storage |
|------|----------|---------------|
| `maintainer` | Repo owner, team with push access | In-repo `.beads/` |
| `contributor` | Fork contributor, OSS contributor | Separate planning repo |

You can also configure the role manually. Skip these alternatives for the demo.

```bash
# Set as contributor
git config beads.role contributor

# Set as maintainer
git config beads.role maintainer

# Check current role
git config --get beads.role
```

**Note:** If `beads.role` is not configured, beads falls back to URL-based detection (deprecated). Check the role with `git config --get beads.role`.

## Your first issues

```bash
bd create "Draft the README"
```

```text
✓ Created issue: beads-demo-331 — Draft the README
  Priority: P2
  Status: open
```

`beads-demo-331` is the draft's ID. **Your IDs will differ.** Copy the
ID you see and use it wherever this example shows `beads-demo-331`.
[Hash IDs](/core-concepts/hash-ids) let people create issues independently in different clones.

Now create the review and take note of its ID too.

```bash
bd create "Review the README"
```

```text
✓ Created issue: beads-demo-998 — Review the README
  Priority: P2
  Status: open
```

List both issues with `bd list`.

## Hierarchical issues (epics)

For large features, use hierarchical IDs to organize work. **Skip to [Add dependencies](#add-dependencies) for the README demo.** Try this example in a separate project so the extra issues don't appear in your ready queue.

```bash
# Create epic (generates parent hash ID)
bd create "Auth System" -t epic -p 1
```

```text
✓ Created issue: beads-demo-aop — Auth System
```

Use the epic ID you received with `--parent`.

```bash
bd create "Design login UI" -p 1 --parent beads-demo-aop
bd create "Backend validation" -p 1 --parent beads-demo-aop
bd create "Integration tests" -p 1 --parent beads-demo-aop

# View hierarchy
bd children beads-demo-aop
```

Output:
```text
○ beads-demo-aop P1 [epic] Auth System
├── ○ beads-demo-aop.1 P1 Design login UI
├── ○ beads-demo-aop.2 P1 Backend validation
└── ○ beads-demo-aop.3 P1 Integration tests
```

Children inherit the epic's labels by default — if the epic carries a size/effort label, see [Labels](/core-concepts/labels) for how to keep it off the children.

## Add dependencies

`bd dep add` takes the blocked issue first and its blocker second.

```bash
# The review depends on the draft
bd dep add beads-demo-998 beads-demo-331

# View the tree
bd dep tree beads-demo-998
```

Output:
```text
beads-demo-998: Review the README [P2] (open) [BLOCKED]
    └── beads-demo-331: Draft the README [P2] (open) [blocks]
```

`bd list` still shows both open issues.

## Find ready work

```bash
bd ready
```

Output:
```
○ beads-demo-331 P2 Draft the README
```

Only the draft is ready because the review is blocked.

**Understanding why:** Use `--explain` to see the full graph reasoning:

```bash
bd ready --explain
```

Output:
```
● Ready (1 issues):

  beads-demo-331 [P2] Draft the README
    Reason: no blocking dependencies
    Unblocks: 1 issue(s)

● Blocked (1 issues):

  beads-demo-998 [P2] Review the README
    ← blocked by beads-demo-331: Draft the README [open]

─ Summary: 1 ready, 1 blocked
```

**Note:** `bd ready` is not the same as `bd list --status open`. The `list` command shows all open issues regardless of blockers. The `ready` command computes the dependency graph and only shows truly unblocked work.

## Work the queue

```bash
# Claim the draft to assign it to yourself and mark it in progress
bd update beads-demo-331 --claim

# Complete it
bd close beads-demo-331 --reason "Draft complete"

# Check ready work again
bd ready
```

```text
✓ Updated issue: beads-demo-331 — Draft the README
✓ Closed beads-demo-331 — Draft the README: Draft complete
○ beads-demo-998 P2 Review the README
```

Now the review is ready. Keep this project for [A Tour of Beads](/getting-started/tour) or [practice an agent handoff](/getting-started/agents). The remaining sections are optional.

## Track progress

```bash
# See blocked issues
bd blocked

# View statistics
bd stats
```

## Team sync

The demo has no remote. In a shared project, [check the destination](/getting-started/sync-setup) before publishing issue history. Dolt stores data under `refs/dolt/data` on the same Git remote, separate from standard Git refs. In repos with `origin`, `bd init` configures that Dolt remote automatically.

```bash
bd dolt remote list
```

Only if no remote is configured, add your repository URL, for example:

```bash
bd dolt remote add origin git+ssh://git@github.com/org/repo.git
```

```bash
# Push your issues
bd dolt push

# Pull teammates' changes
bd dolt pull
```

When a teammate clones the repo, `bd bootstrap` auto-detects the existing database on `refs/dolt/data`, clones it, and wires `origin` for future `bd dolt push` / `bd dolt pull`.

See [`bd dolt`](/cli-reference/dolt) for CLI details. For remote configuration, see [Dolt architecture](/architecture/dolt); for federation, see [federation](/multi-agent/federation).

## Optional: Notion sync

If you keep project issues in Notion, supply `NOTION_TOKEN` through your shell or secret manager. See [Notion setup](/integrations/notion).

`bd config set` never writes the token to the Dolt database, so `bd dolt push` does not send it to a remote. It writes the token to `.beads/config.yaml` instead, and refuses when that file is tracked by git, as it is after `bd init` in a git repository.

Then either create a new Beads database under a parent page or connect to an existing target. Replace `PAGE_ID` with the parent page ID or `NOTION_URL` with the database or data source URL.

```bash
bd notion init --parent PAGE_ID
# or
bd notion connect --url NOTION_URL
```

Directly setting `notion.data_source_id` remains available as an escape hatch for advanced setups.

Check which auth source is active and whether the target schema is ready:

```bash
bd notion status
bd notion status --json
```

Preview with `bd notion sync --dry-run`. Check the target before running `bd notion sync`, which both imports and publishes issues. For one direction, use `bd notion sync --pull` or `bd notion sync --push`.

## Database location

By default (embedded mode), data is stored in `.beads/embeddeddolt/` within your repository.
In server mode, data is managed by the external `dolt sql-server`.

## Migrating databases

[Back up before upgrading](/getting-started/upgrading). In Beads 1.4.0, `bd migrate schema` grants consent for a one-way migration. Only the designated operator should run it.

```bash
# Inspect migration plan (AI agents)
bd migrate --inspect --json

# Check schema and config
bd info --schema --json

# Preview migration changes
bd migrate --dry-run
```

**AI agents:** Stop at a migration refusal and show the options to the operator.

## Database maintenance

As your project accumulates closed issues, the database grows. Manage size with these commands:

```bash
# View compaction statistics
bd admin compact --stats

# Preview compaction candidates (30+ days closed)
bd admin compact --analyze --json

# Apply agent-generated summary
bd admin compact --apply --id bd-42 --summary summary.txt
```

In server mode, [back up](/getting-started/upgrading#back-up-first-with-the-binary-you-have-now) and preview permanent deletions with `bd admin cleanup --dry-run`. Embedded mode does not support `bd admin cleanup` in 1.4.0.

**When to compact:**
- Database file > 10MB with many old closed issues
- After major project milestones when old issues are no longer relevant
- Before archiving a project phase

**Note:** Compaction is permanent graceful decay. Original content is discarded but recoverable via `bd restore <id>` (from the pre-compaction snapshot, with Dolt history as fallback).

## Next steps

- Add labels: `bd create "Task" -l "backend,urgent"`
- Filter ready work: `bd ready --priority 1`
- Explain the graph: `bd ready --explain`
- Check graph integrity: `bd graph check`
- Search issues: `bd list --status open`
- Detect cycles: `bd dep cycles`
- Gates for PR/CI sync: [`bd gate`](/cli-reference/gate)
- More sync scenarios: [`bd dolt`](/cli-reference/dolt)
- Full command list: [CLI Reference](/cli-reference/index)

See the [repository README](https://github.com/gastownhall/beads/blob/main/README.md) for an overview and links to deeper docs.
