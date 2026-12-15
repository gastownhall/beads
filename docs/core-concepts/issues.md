---
title: "Issues & Dependencies"
description: "The issue model: fields, types, priorities, and the dependencies that decide what work is ready"
---

Each bead records a piece of work. Use dependencies to tell Beads when
work can start, labels to group issues and metadata for project-specific
fields.

## Issue Structure

`bd show <id> --json` returns an array even for one issue. For example,
filter the response to the fields your script needs with `jq`.

```bash
bd show bd-a1b2 --json | jq '.[0] | {id, title, issue_type, status, priority}'
```

Example with a sample ID (replace `bd-a1b2` with an ID from `bd list`).

```json
{
  "id": "bd-a1b2",
  "title": "Implement authentication",
  "issue_type": "feature",
  "status": "open",
  "priority": 1
}
```

See the [JSON reference](/reference/json-schema) for the complete response.

## Issue Types

| Type | Use Case |
|------|----------|
| `bug` | Something broken that needs fixing |
| `feature` | New functionality |
| `task` | Work item (tests, docs, refactoring) |
| `epic` | Large feature with subtasks |
| `chore` | Maintenance (dependencies, tooling) |

## Priorities

| Priority | Level | Examples |
|----------|-------|----------|
| 0 | Critical | Security, data loss, broken builds |
| 1 | High | Major features, important bugs |
| 2 | Medium | Nice-to-have features, minor bugs |
| 3 | Low | Polish, optimization |
| 4 | Backlog | Future ideas |

## Creating Issues

```bash
# Basic issue
bd create "Fix login bug" -t bug -p 1

# With description
bd create "Add password reset" \
  --description="Users need to reset forgotten passwords via email" \
  -t feature -p 2

# With labels
bd create "Update dependencies" -t chore -l "maintenance,security"

# JSON output for agents
bd create "Task" -t task --json
```

## Labels and metadata

Try this in a scratch project. `bd label rename` changes the label across
the entire database, including closed issues and wisps. See
[Renaming labels](/core-concepts/labels#renaming-labels) and
[Count issues by metadata](/core-concepts/metadata#count-issues-by-metadata).

```bash
id=$(bd create "Fix login timeout" -t bug -l authn --metadata '{"team":"identity","area":"login"}' --silent)
bd count --metadata-field team=identity --metadata-field area=login
bd label rename authn auth --dry-run
```

The count includes issues that match both fields. The preview shows how
many issues would change and lists up to ten. Check it before applying.

```bash
bd label rename authn auth
bd show "$id"
```

An issue that already has `auth` keeps it and loses `authn`. Repeating
the rename after the old label is gone changes nothing.

## Reading long discussions

Using the same issue, add two comments and read the latest one.

```bash
bd comments add "$id" "Reproduced on mobile"
bd comments add "$id" "Check token expiry"
bd show "$id" --comments-tail 1
```

The text view reports one hidden comment and shows “Check token expiry”.
Omit `--comments-tail` or pass `0` to read them all.

For agents, `bd show "$id" --json` returns `comment_count` and sets
`comments_omitted` to `true` when it leaves out comment bodies.
`--comments-tail` only affects text. Request `--json --include-comments`
when you need the full thread.

## Dependencies

### Blocking Dependencies

`bd dep add <blocked> <blocker>` makes the first bead wait for the second.
Use `bd dep tree <id>` to see dependencies and `bd ready --explain` to see
why work is blocked. The [Quick Start](/getting-started/quickstart#add-dependencies)
shows the effect of closing a blocker.

### Structural Relationships

These links organize work. A blocked parent can also keep its children out of ready work.

```bash
# Parent-child (epic subtasks)
bd create "Epic" -t epic
bd create "Subtask" --parent bd-42

# Discovered-from (found during work)
bd create "Found bug" --deps discovered-from:bd-42

# Related (soft link)
bd dep relate bd-1 bd-2
```

### Dependency Types

| Type | Description | Ready Queue Impact |
|------|-------------|-------------------|
| `blocks` | Hard dependency | Yes - blocked items not ready |
| `parent-child` | Epic/subtask hierarchy | Indirectly, through the parent |
| `discovered-from` | Tracks origin of discovery | No |
| `related` | Soft relationship | No |

## Hierarchical Issues

For large features, use hierarchical IDs:

```bash
# Create epic
bd create "Auth System" -t epic -p 1
# Returns: bd-a3f8e9

# Child tasks auto-number
bd create "Design login UI" --parent bd-a3f8e9     # bd-a3f8e9.1
bd create "Backend validation" --parent bd-a3f8e9  # bd-a3f8e9.2

# View hierarchy
bd dep tree bd-a3f8e9
```

## Updating Issues

```bash
# Change status
bd update bd-42 --claim

# Change priority
bd update bd-42 --priority 0

# Add labels
bd update bd-42 --add-label urgent

# Multiple changes
bd update bd-42 --claim --priority 1 --add-label "in-review"
```

## Closing Issues

```bash
# Simple close
bd close bd-42

# With reason
bd close bd-42 --reason "Implemented in PR #123"

# JSON output
bd close bd-42 --json
```

## Searching and Filtering

```bash
# By status
bd list --status open
bd list --status in_progress

# By priority
bd list --priority 1
bd list --priority-max 1  # P0 and P1

# By type
bd list --type bug

# By label
bd list --label-any urgent,critical
bd list --label backend,security

# Combined filters
bd list --status open --priority 1 --type bug --json
```
