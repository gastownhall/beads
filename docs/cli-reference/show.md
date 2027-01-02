---
title: "bd show"
description: "Show issue details"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc show`.

Show issue details

```
bd show [id...] [--id=<id>...] [--current] [flags]
```

**Aliases:** view

**Flags:**

```
      --as-of string         Show issue as it existed at a specific commit hash or branch (requires Dolt; commit hashes must be the full 32-character hash from 'bd history', not a prefix)
      --brief-deps           Reduce each dependency to its identity fields in JSON output (--json only; drops description, design, notes and acceptance criteria)
      --children             Show only the children of this issue
      --comments-tail int    Render only the last N comments in text output, preceded by one elision line naming how many older ones were hidden (text output only, except that with --head it also sets how many comments --json carries; 0 renders every comment unchanged and is the default without --head; N must be >= 0)
      --current              Show the currently active issue (in-progress, hooked, or last touched)
      --head                 Show a short view of a long issue: the last 1 KB of the notes in place of the description, design, notes and acceptance criteria, and the last 3 comments (--comments-tail N changes the count), followed by one line naming what was withheld; the header, labels, metadata and dependency lists print as usual, and a comment is never cut. With --json the same subset is one object per issue: description, design and acceptance_criteria are absent, notes is the last 1 KB, comments holds the newest bodies, each dependency is reduced as by --brief-deps, and a withheld object counts what was left out (cannot be combined with --short, --long, --refs, --children, --thread, --as-of, --watch or --include-comments)
      --id stringArray       Issue ID (use for IDs that look like flags, e.g., --id=gt--xyz)
      --include-comments     Stream full comment bodies in JSON output (--json only; may be slow on issues with many comments). Without it the comments field is absent entirely, not truncated: an issue with comments carries comment_count and comments_omitted=true, so check those before reading an absent comments field as none.
      --include-dependents   Stream full dependent issues in JSON output (--json only; may be slow on hub beads)
      --local-time           Show timestamps in local time instead of UTC (date-only fields are always local)
      --long                 Show all available fields (extended metadata, agent identity, gate fields, etc.)
      --refs                 Show issues that reference this issue (reverse lookup)
      --short                Show compact one-line output per issue
      --thread               Show full conversation thread (for messages)
  -w, --watch                Watch for changes and auto-refresh display
```
