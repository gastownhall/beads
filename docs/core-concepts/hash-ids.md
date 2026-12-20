---
title: Hash-based IDs
description: Why beads uses collision-resistant hash IDs like bd-a1b2 to reduce conflicts across agents and branches
---

Understanding beads' collision-resistant ID system.

## The Problem

Traditional sequential IDs (`#1`, `#2`, `#3`) break when:
- Multiple agents create issues simultaneously
- Different branches have independent numbering
- Forks diverge and later merge

```mermaid
flowchart TD
    subgraph seq["Sequential IDs — collision on merge"]
        a1["agent A creates #7"] --> m1["merge: two different #7s ✗"]
        b1["agent B creates #7"] --> m1
    end
    subgraph hash["Hash IDs — no coordination needed"]
        a2["agent A creates bd-a1b2"] --> m2["merge: both IDs survive ✓"]
        b2["agent B creates bd-f14c"] --> m2
    end
```

## The Solution

Beads uses hash-based IDs:

```
bd-a1b2c3    # Short hash
bd-f14c      # Even shorter
bd-a3f8e9.1  # Hierarchical (child of bd-a3f8e9)
```

**Properties:**
- Checked for uniqueness in the local database
- No coordination needed between creators
- Merge-friendly across branches
- Predictable length (configurable)

## How Hashes Work

IDs are generated from:
- Issue title
- Description and creator
- Creation timestamp
- A number that changes on each retry

```bash
# Create issue - ID assigned automatically
bd create "Fix authentication bug"
# Returns: bd-7x2f
```

## Hierarchical IDs

For epics and subtasks:

```bash
# Parent epic
bd create "Auth System" -t epic
# Returns: bd-a3f8e9

# Children auto-increment
bd create "Design UI" --parent bd-a3f8e9    # bd-a3f8e9.1
bd create "Backend" --parent bd-a3f8e9      # bd-a3f8e9.2
bd create "Tests" --parent bd-a3f8e9        # bd-a3f8e9.3
```

Benefits:
- Clear parent-child relationship
- No namespace collision (parent hash is unique)
- Up to 3 levels of nesting

## ID Configuration

Configure ID prefix and length:

```bash
# Choose the prefix when initializing a new project
bd init --prefix myproject

# Set a minimum hash length (default: 3)
bd config set min_hash_length 6

bd create "Test"
# Returns: myproject-y8tzwa
```

For an existing project, see [Prefix Rename](/reference/advanced#prefix-rename).

## Collision Handling

If a generated ID is already taken, Beads retries with a different hash
and can [increase the length](/core-concepts/adaptive-ids#collision-resolution).
When importing issues, an existing ID identifies the same issue.

## Working with IDs

```bash
# Partial ID matching
bd show a1b2     # Finds bd-a1b2...
bd search auth   # Search by text

# Full ID required for ambiguous cases
bd show bd-a1b2c3d4

# List with full IDs
bd list
```

### `bd comment` and `bd delete` require the full id

Every command above resolves an abbreviation the same way, with two deliberate
exceptions: `bd comment <id> "text"` (and its `bd comments add` twin) and
`bd delete` accept only a full, exact id, never an abbreviation. This is a
policy trade for an agent fleet, not an oversight: an abbreviation that happens
to be a leading-prefix match for the wrong issue would land the write there
instead of erroring. A comment write has no confirmation step to catch it, and
a deletion cannot be undone.

For `bd delete` the wrong match is easy to reach by accident. The id of an
issue that is already gone is still the start of other ids — its child's
(`bd-a3f8e9.1` after `bd-a3f8e9` is deleted), or a longer hash that happens to
begin with it — so retrying a delete or re-running a `--from-file` list would
otherwise reach an issue nobody named. The refusal says delete needs the full
id and names the ids the input matches.

Reads and every other mutation (`show`, `close`, `update`, …) keep accepting
abbreviations as documented above.

```bash
bd show a1b2              # OK — abbreviation resolves for reads
bd close a1b2              # OK — abbreviation resolves for other writes
bd comment a1b2 "text"     # refused — comment writes require the full id
bd comment bd-a1b2c3d4 "text"   # OK — use the full id from `bd show`
bd delete a1b2             # refused — deletes require the full id
bd delete bd-a1b2c3d4      # OK — previews the deletion; add --force to delete
```

A reserved word (`list`, `add`, `rm`, `delete`) as `bd comment`'s id
positional is refused the same way, for a related reason: `bd comment list
"text"` almost always means the caller confused the singular shorthand with the
plural `bd comments list`/`bd comments add <id> "text"`, not that an issue is
literally named `list`.

## Migration from Sequential IDs

To use hash IDs for new issues without changing existing sequential IDs,
run `bd config set issue_id_mode hash`. See [ID modes](/reference/configuration#sequential-counter-ids).

## Best Practices

1. **Use short references** - `bd-a1b2` is usually unique enough, except on
   `bd comment` writes and `bd delete`, which require the full id (see
   [Working with IDs](#working-with-ids) above)
2. **Use `--json` for scripts** - Parse full ID programmatically
3. **Reference by hash in commits** - `Fixed bd-a1b2` in commit messages
4. **Let hierarchies form naturally** - Create epics, add children as needed
