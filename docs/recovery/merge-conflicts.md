---
title: Merge Conflicts
description: Resolve Dolt merge conflicts
---

This runbook helps you resolve merge conflicts that occur during Dolt sync operations.

## Symptoms

- `bd dolt pull` fails with conflict errors. When issues conflict, the error ends with their IDs: `(conflicting issues: bd-a1b2)`
- Different issue states between clones

## Diagnosis

For a schema fork or migration refusal, follow [upgrade recovery](/recovery/upgrade). For row conflicts, use a workspace with direct database access.

```bash
bd conflicts list
bd conflicts show
```

Both show nothing when the pull aborted its merge, which its error says. Run `bd show` on the issues the error names in each clone instead.

## Solution

**Step 1:** Pause writers and [back up the database](/getting-started/upgrading#back-up-first-with-the-binary-you-have-now).

**Step 2:** Inspect each conflicting issue using its full ID.
```bash
bd conflicts show bd-a1b2 --all-fields
```

**Step 3:** For an issue present on both sides, save any edits you need from the other side. Choose `bd conflicts resolve bd-a1b2 --ours` for the local row or `bd conflicts resolve bd-a1b2 --theirs` for the incoming row. This replaces the entire row. For deletions or other tables, see [resolution options](/cli-reference/conflicts).

**Step 4:** Verify state
```bash
bd conflicts list
bd show bd-a1b2
```

**Step 5:** Reapply any saved edits, then push the resolved state
```bash
bd dolt push
```

## Prevention

- Sync before and after work sessions using `bd dolt pull` / `bd dolt push`
- Avoid concurrent modifications from multiple clones without the Dolt server running
