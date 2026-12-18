---
title: Adaptive ID Length
description: How hash ID length scales with database size to stay short while avoiding collisions
---

Beads uses adaptive hash ID lengths that automatically scale based on database size, optimizing for readability in small databases while preventing collisions as databases grow.

## Motivation

- **Small databases**: Very short, readable IDs like `bd-a3f` (3 chars)
- **Larger databases**: Longer IDs like `bd-a3f2` or `bd-7f3a8` reduce the risk of collisions

## How It Works

### Birthday Paradox Math

The collision probability is calculated using:

```
P(collision) ≈ 1 - e^(-n²/2N)
```

Where:
- `n` = number of existing top-level issues with the same prefix
- `N` = total possible IDs (36^length for lowercase alphanumeric)

### Default Thresholds (25% max collision)

| Existing issues | Starting length | Estimated collision probability |
|-----------------|-----------------|---------------------------------|
| 0-163           | 3 chars         | ~10% at 100                     |
| 164-983         | 4 chars         | ~7% at 500                      |
| 984-5898        | 5 chars         | ~2% at 1500                     |
| 5899-35389      | 6 chars         | ~2% at 10000                    |

The probability is for at least one collision among `n` hashes before
retries. The starting length continues to grow up to 8 characters.

### Collision Resolution

If a candidate ID is taken, Beads tries up to 10 candidates at each length
before adding a character. It stops when it finds a free ID or exhausts
the available lengths.

## Configuration

Adaptive ID length is automatically enabled when using `issue_id_mode=hash`. You can customize the behavior:

### Max Collision Probability

Default: 25% (0.25)

```bash
# More lenient (allow up to 50% collision probability)
bd config set max_collision_prob "0.50"

# Stricter (only allow 1% collision probability)
bd config set max_collision_prob "0.01"
```

### Minimum Hash Length

Default: 3 chars

```bash
# Start with 5-char IDs minimum
bd config set min_hash_length "5"

# Very short IDs (use with caution)
bd config set min_hash_length "3"
```

### Maximum Hash Length

Default: 8 chars

```bash
# Restore the default upper bound
bd config set max_hash_length "8"
```

## Examples

### Default Configuration

```bash
# Initialize with hash IDs
bd init --prefix myproject

# The first issue starts with 3 characters
bd create "Fix bug" -p 1
# → myproject-0ab

# With 1000 existing issues, starts with 5 characters
bd create "Add feature" -p 1
# → myproject-7f3a8

# At 10,000 issues, uses 6-char IDs
bd create "Refactor" -p 1
# → myproject-b9d1e4
```

### Custom Configuration

```bash
# Very strict collision tolerance
bd config set max_collision_prob "0.01"

# With 1% threshold and 100 issues, uses 4-char IDs
# (collision probability is ~0.3% with 4 chars)

# Force minimum 5-char IDs for consistency
bd config set min_hash_length "5"

# New hash IDs will be at least 5 chars now
bd create "Task" -p 1
# → myproject-7f3a8
```

## Implementation Details

### Database Schema

Configuration is stored in the `config` table:

```sql
INSERT INTO config (key, value) VALUES ('max_collision_prob', '0.25');
INSERT INTO config (key, value) VALUES ('min_hash_length', '3');
INSERT INTO config (key, value) VALUES ('max_hash_length', '8');
```

### Performance

- Collision probability calculation: ~10ns per call
- ID generation with adaptive length: ~300ns (same as before)
- Database query to count issues: ~100μs

## Migration

### Existing Databases

Changing hash length settings affects new issues. Existing IDs stay the same.

### Sequential to Hash Migration

Switch [ID mode](#alternative-sequential-counter-ids) to `hash` for new
issues. Existing sequential IDs and references stay valid.

## Best Practices

1. **Default is good**: The 25% threshold works well for most use cases
2. **Active archival**: Delete closed issues to keep database small and IDs short
3. **Consistency**: Set `min_hash_length` for a longer minimum

## Future Enhancements

Potential improvements (not yet implemented):

- **Automatic scaling notifications**: Warn when approaching threshold
- **Per-workspace thresholds**: Different configs for different projects
- **Dynamic adjustment**: Auto-adjust threshold based on observed collision rate
- **Compaction-aware**: Don't count compacted issues in collision calculation

## Alternative: Sequential Counter IDs

Adaptive hash IDs are the default, but beads also supports sequential integer IDs
(`bd-1`, `bd-2`, ...) for projects that prefer human-readable numbering.

Counter mode is controlled by the `issue_id_mode` config key:

```bash
# Switch to sequential IDs
bd config set issue_id_mode counter

# Revert to hash IDs (default)
bd config set issue_id_mode hash
```

**Tradeoff:**

- **Hash IDs** (this document): Agents can create issues independently on parallel branches with a low risk of collisions.
- **Counter IDs**: Human-friendly and sequential; require care in multi-branch workflows where counters can diverge.

See [Configuration](/reference/configuration) for full documentation on `issue_id_mode=counter`, including migration
guidance and per-prefix counter isolation.

## Related

- [Hash-based IDs](/core-concepts/hash-ids) - Creating and referencing issues
- [Configuration](/reference/configuration) - All configuration options
