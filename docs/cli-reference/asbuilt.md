---
title: "bd asbuilt"
description: "Experimental: bd's as-built v0 operations, as commands built from the service's reflection"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc asbuilt`.

Experimental: bd's as-built v0 operations on the BDP service this workspace
is connected to (bd connect &lt;url&gt; --protocol bdp), as a command tree built
from the service's own reflection (sys/packages/stdlib/reflect), with no
other metadata.

asbuilt is a binding: a client-side name for the package authority of bd's
v0 operations. Each member's name is a command under it, and running one
calls sys/packages/asbuilt/&lt;memberName&gt;: bd asbuilt getIssue calls
sys/packages/asbuilt/getIssue. A member name with "/" in it nests a
command per segment. Command names match in any case (getissue, getIssue);
help lists them as the service spells them.

Each parameter is a flag, --&lt;name&gt; &lt;value&gt;, sent as a string; an array
parameter is a repeatable flag, sent as an array of strings.
A required parameter can also be given positionally, in declaration order.
Running an operation is bd call &lt;operation&gt; with those arguments: the same
output and the same exit status.

The tree is read from the service every time; nothing is cached. A service
that takes no calls or has no reflection has no tree, and bd asbuilt exits 3.
bd stdlib reflect prints the reflection itself.

Examples:
  bd asbuilt --help
  bd asbuilt getissue bd-a1b


```
bd asbuilt [<operation>...] [args] [--<parameter> <value>...] [flags]
```
