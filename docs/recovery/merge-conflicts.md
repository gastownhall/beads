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

Both show nothing when the pull aborted its merge, which its error says. Follow [After an aborted pull](#after-an-aborted-pull) instead.

## Solution

These steps need live conflicts, the ones `bd conflicts list` shows.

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

## After an aborted pull

`bd conflicts show` and `bd conflicts resolve` have nothing to work on. Settle the issues the error names, then pull again. Take the backup from Step 1 first.

**Step 1:** Run `bd show bd-a1b2` in each clone and find the field both sides changed, often the notes. Save your version of it.

**Step 2:** In the clone whose pull failed, give that field the other clone's value, then pull. bd merges the issues the error does not name.
```bash
bd update bd-a1b2 --notes "<the other clone's notes>" --force
bd dolt pull
```

**Step 3:** Add your version back, then push
```bash
bd note bd-a1b2 "<your notes>"
bd dolt push
```

This keeps both sides' edits. It does not work for an issue that one clone deleted, or that both clones created. On embedded storage, `bd dolt pull --strategy ours` or `--strategy theirs` settles those too, but it takes one side's whole row for **every** issue both clones changed since they last synced, including issues the error does not name. Save the other side's edits to all of them first.

## Prevention

- Sync before and after work sessions using `bd dolt pull` / `bd dolt push`
- Avoid concurrent modifications from multiple clones without the Dolt server running
