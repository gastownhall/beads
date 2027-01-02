---
title: "bd epic"
description: "Epic management commands"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc epic`.

Epic management commands

```
bd epic [command]
```

## bd epic close-eligible

Close epics where all children are complete

```
bd epic close-eligible [flags]
```

**Flags:**

```
      --dry-run         Preview what would be closed without making changes
  -r, --reason string   Close reason applied to every epic closed (default "All children completed")
```

## bd epic status

Show completion progress for every epic that is not closed.

Each such epic is listed once, whatever its status, including epics with no
children. Counts come from parent-child dependencies only: an issue is a
child of an epic when a parent-child dependency links it to the epic
('bd create --parent &lt;epic&gt;' or 'bd dep add &lt;child&gt; &lt;epic&gt; --type parent-child').
An issue whose ID merely extends the epic's ID (e.g. &lt;epic&gt;.1 created with
'bd create --id') has no such link, so it is not counted here, although
'bd children &lt;epic&gt;' lists it by its ID.

An epic with no linked children shows "0/0 children closed (0%)" and is never
eligible for closure. An epic is eligible for closure when it has at least one
linked child and every child is closed with a completing reason (not
duplicate, wontfix or superseded); 'bd epic close-eligible' closes exactly
those epics, and --eligible-only lists only them.

```
bd epic status [flags]
```

**Flags:**

```
      --eligible-only   Show only epics eligible for closure
```
