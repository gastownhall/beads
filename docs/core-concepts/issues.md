---
title: "Issues & Dependencies"
description: "The issue model: fields, types, priorities, and the dependencies that decide what work is ready"
---

Understanding the issue model in beads.

## Issue Structure

`bd show <id> --json` returns an array even for one issue. Here are some of the fields:

```bash
bd show bd-42 --json
```

```json
[
  {
    "id": "bd-42",
    "title": "Implement authentication",
    "description": "Add JWT-based auth",
    "issue_type": "feature",
    "status": "open",
    "priority": 1,
    "labels": ["backend", "security"],
    "created_at": "2024-01-15T10:30:00Z",
    "updated_at": "2024-01-15T10:30:00Z"
  }
]
```

For long threads, `bd show bd-42 --comments-tail 1` shows just the latest comment in text output. Use `--json --include-comments` for all comments in JSON.

## Issue Types

Beads provides twelve built-in issue types:

| Type | Use Case |
|------|----------|
| `bug` | Something broken that needs fixing |
| `feature` | New functionality |
| `task` | Work item (tests, docs, refactoring) |
| `epic` | Large feature with subtasks |
| `chore` | Maintenance (dependencies, tooling) |
| `decision` | Decision, rationale, and alternatives considered |
| `message` | Inter-agent communication |
| `molecule` | Swarm coordination (internal use) |
| `gate` | Asynchronous coordination, including formula gates |
| `spike` | Timeboxed investigation to reduce uncertainty |
| `story` | Feature described from the user's perspective |
| `milestone` | Completion marker for related issues (no work itself) |

Configure additional issue types with `types.custom`, for example:
`bd config set types.custom "convoy,agent"`.

The internal `event` type records audit trails for `set-state` and is separate
from the issue types listed above.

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

For `--due` and `--defer`, include seconds when specifying a time. Beads 1.4.0 and 1.4.1 can save the wrong date for `2027-11-07 08:30`. Use `2027-11-07 08:30:00` (local) or `2027-11-07T08:30:00Z` (UTC).

## Dependencies

### Blocking Dependencies

The `blocks` relationship affects the ready queue:

```bash
# Add dependency: bd-2 depends on bd-1
bd dep add bd-2 bd-1

# View dependencies
bd dep tree bd-2

# See blocked issues
bd blocked

# See ready work (not blocked)
bd ready
```

### Structural Relationships

A blocked parent can keep its children out of the ready queue. The other links below do not affect readiness.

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
bd children bd-a3f8e9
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
