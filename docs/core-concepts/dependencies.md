---
title: Dependencies and Gates
description: Ordering work with blocking and non-blocking dependencies, and gates that wait on PRs, CI, or timers
---

Beads includes a full dependency system for ordering work and a gate system
for bridging external conditions (PR merges, CI runs, timers) into the
dependency graph.

## Adding Dependencies

```bash
# issue-2 depends on issue-1 (issue-1 blocks issue-2)
bd dep add issue-2 issue-1

# Shorthand: issue-1 blocks issue-2
bd dep issue-1 --blocks issue-2

# Alternative flags (equivalent)
bd dep add issue-2 --blocked-by issue-1
bd dep add issue-2 --depends-on issue-1
```

When issue-1 is open, issue-2 won't appear in `bd ready`. Once issue-1
is closed, issue-2 unblocks automatically.

To add dependencies while creating an issue, `bd create --deps` and the
`### Dependencies` (or `### Deps`) section of a `bd create --file` batch take
the same entries:

- a bare id, `depends-on:id` or `blocked-by:id`: the new issue depends on id
- `blocks:id`: id depends on the new issue
- any other type from the table below, written `type:id`

In a file, entries are separated by commas, spaces or newlines, so write no
space after the colon:

```markdown
## Ship the parser

### Deps
issue-1, depends-on:issue-2, blocks:issue-3, discovered-from:issue-4
```

## Removing Dependencies

```bash
bd dep remove issue-2 issue-1
bd dep rm issue-2 issue-1        # alias
```

## Dependency Types

Dependencies have a type that determines whether they block work.

**Blocking types** (affect `bd ready`):

| Type | Meaning | Example |
|------|---------|---------|
| `blocks` (default) | B cannot start until A closes | Task ordering |
| `parent-child` | Children blocked when parent blocked | Epic hierarchies |
| `conditional-blocks` | B runs only if A fails | Error handling paths |
| `waits-for` | B waits for all of A's children | Fanout aggregation |

**Non-blocking types** (graph annotations only):

| Type | Meaning |
|------|---------|
| `related` | Informational link |
| `tracks` | Tracks progress of another issue |
| `discovered-from` | Found during work on another issue |
| `caused-by` | Root cause link |
| `validates` | Test or verification link |
| `supersedes` | Replaced by a different issue (`bd supersede old --with new`) |

Specify with `--type`:

```bash
bd dep add issue-2 issue-1 --type tracks
bd dep add issue-2 issue-1 --type caused-by
```

## Finding Ready Work

`bd ready` shows issues with no open blocking dependencies:

```bash
bd ready
```

Output:
```
○ bd-a1b2 P1 Set up database
```

An issue is ready when ALL of its blocking dependencies are closed.

```bash
# Filter ready work
bd ready --priority 1              # By priority
bd ready --label backend           # By label
bd ready --assignee alice          # By assignee
bd ready --unassigned              # Unassigned only
bd ready --type task               # By issue type
bd ready --sort oldest             # Oldest first
```

## Viewing Blocked Issues

```bash
bd blocked
```

Shows every blocked issue and what blocks it. Use after closing an issue
to see what just unblocked.

## Visualizing Dependencies

### Dependency Tree

```bash
bd dep tree issue-id                    # What does this issue depend on?
bd dep tree issue-id --direction=up     # What depends on this issue?
bd dep tree issue-id --direction=both   # Both directions
bd dep tree issue-id --status=open      # Only open issues
bd dep tree issue-id --max-depth=3      # Limit depth
bd dep tree issue-id --format=mermaid   # Mermaid.js output
```

### Dependency Graph

```bash
bd graph issue-id                       # Single issue DAG
bd graph --all                          # All open issues

# Output formats
bd graph --compact issue-id             # One line per issue
bd graph --box issue-id                 # ASCII boxes with layers
bd graph --dot issue-id | dot -Tsvg > graph.svg   # Graphviz
bd graph --html issue-id > graph.html   # Interactive D3.js
```

The graph organizes issues into layers:
- **Layer 0**: No dependencies (can start immediately)
- **Layer 1**: Depends on layer 0
- **Higher layers**: Depend on lower layers
- **Same layer**: Can run in parallel

### Dependency List

```bash
bd dep list issue-id                    # What does this depend on?
bd dep list issue-id --direction=up     # What depends on this?
bd dep list issue-id --type=tracks      # Filter by type
```

### Cycle Detection

```bash
bd dep cycles
```

Beads also rejects cycles at write time — `bd dep add` checks for
cycles before committing.

## Cross-Repo Dependencies

Dependencies can reference issues in other beads rigs:

```bash
bd dep add local-issue external:other-project:checkout-ready
```

Configure the project path under `external_projects`, then label a target
project issue `provides:checkout-ready`. The dependency blocks until an issue
with that label is closed. `bd ready`, `bd blocked`, and `bd dep tree` resolve
the capability at query time; an unconfigured or unavailable project remains
blocking. The suffix is a capability name, not an issue ID: to depend on one
issue, label it `provides:<name>` and name that.

A target project in proxied-server mode is read through its own proxy, which
bd starts if it is not running. The read creates no database and applies no
migration. The project's `metadata.json` must name its `dolt_database`. While
maintenance (such as a backup restore) holds the project's workspace gate, the
dependency stays blocking.

When your settings rather than the project's choose a managed server's root,
the database there must carry the project's `project_id`; a database with no
identity or another one leaves the dependency blocking.
`BEADS_PROXIED_SERVER_ROOT_PATH` and `BEADS_PROXIED_SERVER_CONFIG` always count;
`BEADS_DOLT_DATA_DIR` and shared-server mode count unless the project's sidecar
sets `root_path`. `BEADS_SKIP_IDENTITY_CHECK=1` turns that check off.

A project is also not read, and the dependency stays blocking, when its own
settings send bd run inside it to another workspace or database than this read
would use:

- its `.beads/redirect` leads to another workspace
- its `.beads/.env` sets `BEADS_DIR` to another workspace
- a `db` key in the user `config.yaml` or in its `.beads/config.yaml` or
  `config.local.yaml` names a path outside its `.beads`, or one inside it that
  bd does not match to that workspace
- its `.beads/.env` sets `BEADS_DOLT_SERVER_DATABASE` to a name other than its
  `dolt_database`

A `db` path is read when it names the project's `.beads`, something directly in
it, or the data directory its `metadata.json` names. A path into a nested
workspace, through a symlink into another one, or deeper than the data
directory is refused.

These are refused whatever your command has set for itself. `BEADS_DB` and
`BD_DB` in its `.beads/.env` are not: bd's issue commands there still use the
project's own workspace.

For a managed server it is also refused when `dolt.shared-server` is on for one
of you and not the other, or when the project's `.beads/.env` sets one of these
to a value your command does not have: `BEADS_PROXIED_SERVER_ROOT_PATH`,
`BEADS_PROXIED_SERVER_CONFIG`, `BEADS_SHARED_SERVER_DIR` in shared-server mode,
or `BEADS_DOLT_DATA_DIR` outside it. A sidecar `root_path` or an exported
`BEADS_PROXIED_SERVER_ROOT_PATH` settles the root, so shared-server mode and the
two directory variables are not compared then. bd itself ignores
`BEADS_PROXIED_SERVER_ROOT_PATH`, `BEADS_DOLT_DATA_DIR` and
`BEADS_SHARED_SERVER_DIR` in a project's `.beads/.env`, so refusing on those
three is extra caution.

**Limits of this read.** The refusals above cover only part of the difference
between this read and `bd` run inside the project. The read takes the `.beads`
directory directly under the path in `external_projects` and the database its
`metadata.json` names; it does not find the workspace the way the project's own
commands do. If those now use another database and an older one is still
reachable from the configured path, the older one answers without any warning.
Your dependency can then stay blocked after the work is closed, or count as
satisfied and put your issue in `bd ready` because the old copy holds a closed
provider. Four differences are not checked. In a linked git worktree or a
secondary jj workspace, `bd` may use the main checkout's `.beads`. With
`BD_REMOTE`, or after `bd connect <name>` in a directory, `bd` inside the
project sends `list`, `show`, `ready`, `create`, `update`, `close` and `delete`
to that remote service unless `BEADS_DIR`, `BEADS_DB`, `BD_DB` or
`BD_NO_PERSONAL_REMOTES` is set, and this read never consults named connections.
A project with no `.beads/config.yaml` of its own picks up one from a parent
directory, and a `db` key there can move its data commands unless `BEADS_DIR`,
`BEADS_DB` or `BD_DB` is set; this read ignores parent directories. Variables
exported only where the project's users run `bd` are invisible to your command.
So point `external_projects` at the root of the workspace that holds the live
database (not a linked worktree, a subdirectory or the `.beads` directory
itself), and update it when that moves. Run inside the project the way its users
run it, `bd context` names the remote or `.beads` directory selected there. A
refused project stays blocking, and the warning names it but not the reason.

If the project's sidecar names an external Dolt server,
`BEADS_PROXIED_SERVER_EXTERNAL_PASSWORD` is not sent to a remote host just
because that sidecar names it. It goes to a loopback address, to a local socket
that is not another user's, to an endpoint already recorded as trusted for that
project, or to the host and port your own proxied-server workspace's sidecar
names, which bd then records as trusted for the project. For any other remote endpoint, whether
seen for the first time or changed from the trusted one, the dependency stays
blocking.

A bare ID whose prefix names another rig (`bd dep add bd-abc gt-123`) is
stored even when bd cannot find it in this database or through routes. `bd dep
add` then warns on stderr that the ID was not found, or says why it could not
be verified (the lookup itself failed, or the routed rig matches it only to
other IDs), and prints the `bd dep remove` command that deletes the edge if the
ID was a typo (`--quiet` silences the warning). Prefix routing cannot open a
rig in proxied-server mode yet
([#5861](https://github.com/gastownhall/beads/issues/5861)), so bd cannot check
an ID routed to such a rig and stores it without a warning.

`bd doctor` cannot check such an edge either: it counts it as a
cross-repository edge not verifiable here instead of reporting it as an
orphaned dependency, and `bd doctor --fix` keeps it. An edge whose target is
under this database's own `issue_prefix` or `allowed_prefixes` and is gone is
still reported and removed.

## Gates

Gates are special issues that block dependent work until an external
condition is met. They bridge the gap between beads (which tracks work)
and external systems (which track code, CI, or time).

### The Problem Gates Solve

When you use Dolt (server or embedded), issue state is decoupled from
code state. Closing a beads issue means "work is done" but the code
may still be on a feature branch, waiting for PR review:

```
issue-1: closed in beads     (work done)
PR #42:  open on GitHub      (code not yet on main)
issue-2: ready              (should it start?)
```

A gate keeps issue-2 blocked until the PR merges, even after issue-1 closes.

### Gate Types

| Type | Condition | Auto-Resolution |
|------|-----------|-----------------|
| `gh:pr` | PR merged | `gh pr view` returns MERGED |
| `gh:run` | CI passes | `gh run view` returns completed + success |
| `timer` | Time elapsed | Current time exceeds timeout |
| `bead` | Another issue closes | Local IDs only. [Resolve cross-rig gates manually](/workflows/gates#known-limitations-multi-rig-and-proxied-server-topologies). |
| `human` | Manual approval | `bd gate resolve <id>` |

### Creating Gates

Choose the condition that should block `issue-2`:

```bash
# Wait for PR #42 to merge
bd gate create --type=gh:pr --blocks issue-2 --await-id=42

# Wait for a CI run
bd gate create --type=gh:run --blocks issue-2 --await-id=12345

# Wait 30 minutes
bd gate create --type=timer --blocks issue-2 --timeout=30m

# Manual approval gate
bd gate create --type=human --blocks issue-2 --title="Deploy approval"
```

### Wiring Gates into Dependencies

`--blocks` adds the dependency when you create the gate. For an existing gate, use `bd dep add`:

```bash
# issue-2 waits for the gate (which waits for PR #42)
bd dep add issue-2 <gate-id>
```

### Checking Gates

`bd gate check` evaluates all open gates and closes resolved ones:

```bash
bd gate check                    # Check all gates
bd gate check --type=gh:pr       # Only PR gates
bd gate check --type=gh:run      # Only CI gates
bd gate check --type=timer       # Only timers
bd gate check --dry-run          # Preview without changes
bd gate check --escalate         # Escalate failed gates
```

Escalation marks gates whose conditions failed (e.g., PR closed without
merge, CI run failed) so they surface for attention.

### Listing and Inspecting Gates

```bash
bd gate list                     # Open gates
bd gate list --all               # Including closed
bd gate show <gate-id>           # Full details
```

### Manual Resolution

For `human` gates or overrides:

```bash
bd gate resolve <gate-id> --reason "Approved by team lead"
```

### Discovering CI Run IDs

When you create a `gh:run` gate before the run starts, `bd gate discover`
matches gates to GitHub Actions runs using heuristics (commit SHA, branch,
timing):

```bash
bd gate discover                 # Auto-match gates to runs
bd gate discover --dry-run       # Preview matches
bd gate discover --branch main   # Filter by branch
```

### Automating Gate Checks

Run `bd gate check` periodically to auto-close resolved gates:

- **CI step**: Add to your GitHub Actions workflow
- **Cron**: `*/5 * * * * cd /path/to/repo && bd gate check`
- **Agent hook**: Run at session start or after PR operations

## Recipes

### PR Merge Gate (Common)

Agent A finishes work, opens PR, creates a gate so Agent B waits for merge:

```bash
# Agent A
bd update issue-1 --status=in_progress
# ... write code, open PR #42 ...
bd gate create --type=gh:pr --blocks issue-2 --await-id=42
bd close issue-1

# Agent B
bd ready                         # issue-2 not shown (gate open)
# ... PR #42 merges ...
bd gate check                    # gate closes
bd ready                         # issue-2 appears
```

### CI Gate Before Deploy

```bash
bd gate create --type=gh:run --blocks deploy-task --await-id=12345
```

### Epic with Ordered Phases

```bash
bd create "Auth System" -t epic
bd create "Design" --parent <epic>
bd create "Implement" --parent <epic>
bd create "Test" --parent <epic>

bd dep add <implement> <design>
bd dep add <test> <implement>

bd dep tree <epic>
bd ready                         # Only "Design" is ready
```

## See Also

- [Quick Start](/getting-started/quickstart) — First steps with dependencies
- [Molecules](/workflows/molecules) — Molecule workflows using gates and dependencies
- [Agent Coordination](/multi-agent/coordination) — Cross-repo dependency patterns
- [Dolt Backend for Beads](/architecture/dolt) — Dolt backend configuration
- [CLI Reference](/cli-reference/index) — Full command reference
