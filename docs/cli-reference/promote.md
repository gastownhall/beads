---
title: "bd promote"
description: "Promote a wisp to a permanent bead"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc promote`.

Promote a wisp (ephemeral issue) to a permanent bead.

This copies the issue from the wisps table (dolt_ignored) to the permanent
issues table (Dolt-versioned), preserving labels, dependencies, events, and
comments. The original ID is preserved so all links keep working.

A comment is added recording the promotion and optional reason.

For a no-history bead that is not ephemeral (for example, one created with
--no-history), use bd update &lt;id&gt; --persistent to make it durable. bd promote
refuses that bead even though it may be stored in the wisps table.

Examples:
  bd promote bd-wisp-abc123
  bd promote bd-wisp-abc123 --reason "Worth tracking long-term"

```
bd promote <wisp-id> [flags]
```

**Flags:**

```
  -r, --reason string   Reason for promotion
```
