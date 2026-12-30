---
title: "bd rename-prefix"
description: "Rename the issue prefix for all issues in the database"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc rename-prefix`.

Rename the issue prefix for all issues in the database.
This will update all issue IDs and all text references across all fields.

USE CASES:
- Shortening long prefixes (e.g., 'knowledge-work-' → 'kw-')
- Rebranding project naming conventions
- Consolidating multiple prefixes after database corruption
- Migrating to team naming standards

Prefix validation rules:
- Allowed characters: lowercase letters, numbers, hyphens
- Must start with a letter
- Must end with a hyphen (e.g., 'kw-', 'work-')
- Cannot be empty or just a hyphen

Multiple prefix detection and repair:
If issues have multiple prefixes (corrupted database), use --repair to consolidate them.
The --repair flag will rename all issues with incorrect prefixes to the new prefix,
preserving issues that already have the correct prefix. Each renamed issue keeps
its suffix (taxdb-u6ch -&gt; mtg-u6ch, cre-db-c2a.3 -&gt; mtg-c2a.3); source IDs are
split by issue_prefix, allowed_prefixes and the prefixes found on the rows. When
a family's root is already live, claimed by another family or retired, the whole
family moves to one new hash root (mtg-&lt;8 hex&gt;) and the move is reported.
Text references are rewritten only inside the renamed issues. Dependencies
follow the renames. An edge between two prefixes is re-pointed by removing
and re-adding it, so it records the repair's actor and time; one that storage
refuses to re-add is left as it was and reported.

Changing the prefix for new issues only:
--mint-only makes new issues use the new prefix and leaves every existing ID
and text reference as it is. The old prefix is added to allowed_prefixes, so
explicit --id values and children of existing issues keep working. A
dependency between an old-prefix and a new-prefix issue does not block: it is
stored as a reference to another repository, which bd ready ignores. A later
--repair consolidates the prefixes and re-points those dependencies.

EXAMPLES:
  bd rename-prefix kw-                # Rename from 'knowledge-work-' to 'kw-'
  bd rename-prefix mtg- --repair      # Consolidate multiple prefixes into 'mtg-'
  bd rename-prefix team- --dry-run    # Preview changes without applying
  bd rename-prefix kb- --mint-only    # New issues get 'kb-'; existing IDs stay

NOTE: This is a rare operation. Most users never need this command.

```
bd rename-prefix <new-prefix> [flags]
```

**Flags:**

```
      --dry-run     Preview changes without applying them
      --mint-only   Mint new issues under the new prefix; keep existing IDs and accept the old prefix
      --repair      Repair database with multiple prefixes by consolidating them
```
