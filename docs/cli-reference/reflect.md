---
title: "bd reflect"
description: "Experimental: list the package members the connected BDP service offers"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc reflect`.

Experimental: list the package members (operations, types and channels)
the BDP service this workspace is connected to offers (bd connect &lt;url&gt;
--protocol bdp). It calls the standard library's reflect,
sys/packages/stdlib/reflect: the same call as bd stdlib reflect and
bd call sys/packages/stdlib/reflect, with the same output (text by default,
a table of the members; --output-mode json or raw for the outcome) and exit
status.

  --memberType  only members of this kind: operation, type or channel
  --authority   only members of the package this authority URL names

Exit status: 0 success; 4 any other outcome, or a refusal; 3 the service has
no reflect or does not take calls; 1 bd could not make the call.

Examples:
  bd reflect
  bd reflect --memberType operation
  bd reflect --memberType operation --authority https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml

```
bd reflect [--memberType operation|type|channel] [--authority <url>] [flags]
```

**Flags:**

```
      --authority string     only members of the package this authority URL names
      --memberType string    only members of this kind: operation, type or channel
      --output-mode string   text (shape-aware), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text
```
