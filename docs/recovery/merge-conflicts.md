---
title: Merge Conflicts
description: Inspect conflicting issue edits after a Dolt pull and decide which changes to keep.
---

If a pull reports a schema fork, different primary keys or a migration
refusal, stop and follow [upgrade recovery](/recovery/upgrade). The steps
below apply to conflicting rows in an open merge.

## Inspect the merge

Pause writers and [preserve the database](/getting-started/upgrading#back-up-first-with-the-binary-you-have-now).
In a proxied workspace have the operator work from a workspace with direct
database access.

```bash
bd conflicts list
bd conflicts show
```

Review the table, issue ID and fields on each side. If no live conflicts
are listed, check the original pull error and [sync failures](/recovery/sync-failures)
before trying another push.

## Resolve one issue at a time

For an issue present on both sides, run `bd conflicts show <id> --all-fields`
with its full ID. Save any values you'll need from the other side. The
choice applies to the entire row.

- To keep the local row, use `bd conflicts resolve <id> --ours`.
- To keep the incoming row, use `bd conflicts resolve <id> --theirs`.

If one side deleted the issue, or another table is involved, review
[the resolution options](/cli-reference/conflicts) with the other writer.
A table-wide choice can discard unrelated changes.

## Verify before pushing

By default Beads commits the merge when the last conflict is resolved.
Check `bd conflicts list` again and inspect each affected issue with
`bd show <id>`. Reapply any edits you saved, then run `bd dolt push`.
