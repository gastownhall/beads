---
title: "bd stdlib"
description: "Experimental: the BDP standard library's operations, as commands built from the service's reflection"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc stdlib`.

Experimental: the BDP standard library's operations on the BDP service this
workspace is connected to (bd connect &lt;url&gt; --protocol bdp), as a command
tree built from the service's own reflection (sys/packages/stdlib/reflect),
with no other metadata.

stdlib is a binding: a client-side name for the standard library's package
authority. Each member's name is a command under it, and running one calls
sys/packages/stdlib/&lt;memberName&gt;: bd stdlib reflect calls
sys/packages/stdlib/reflect. Parameters, positionals, case matching and
exit status are as for bd asbuilt.

reflect lists a service's package members:
  --memberType  only members of this kind: operation, type or channel
  --authority   only members of the package this authority URL names

Examples:
  bd stdlib --help
  bd stdlib reflect --memberType operation
  bd stdlib reflect --memberType operation --authority https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml


```
bd stdlib [<operation>...] [args] [--<parameter> <value>...] [flags]
```
