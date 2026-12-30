---
title: "bd call"
description: "Call any operation of the BDP service this workspace is connected to (bd bdp call)"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc call`.

Call one operation of the BDP service this workspace is connected to
(bd connect &lt;url&gt; --protocol bdp), by its operation path, and print the
outcome.

The operation path may be given with or without a leading "/":
sys/packages/stdlib/reflect and /sys/packages/stdlib/reflect are the same
operation. bd knows nothing about the operation; it sends the arguments you
give and prints what the service answers.

Arguments:
  --arguments '&lt;json object&gt;'  each member becomes one argument, its value
                               sent as the JSON it is
  --arg name=value             one argument whose value is the string after
                               the first "="; repeatable

Both can be given; an --arg replaces an --arguments member of the same name.

The outcome is printed as BDP Core encodes it: &#123;"kind": "success", "value":
...&#125;, &#123;"kind": "failure", "error": ...&#125;, &#123;"kind": "fault", "problem": ...&#125; or
&#123;"kind": "canceled", "reason": ...&#125;. A call the service refused before running
it (bad arguments, no credential, no such operation) has no outcome: bd prints
&#123;"problem": ...&#125; and names the problem on stderr.

Output (--output-mode): text (the default: the success value as a table or
property view, a refusal's problem as a property view), json (the outcome,
pretty) or raw (the outcome, compact; --json is raw). The bdp.output-mode
setting changes the default (see bd bdp --help).

Exit status: 0 success; 4 any other outcome, or a refusal; 3 the service has
no such operation or does not take calls; 1 bd could not make the call.

Examples:
  bd call sys/packages/stdlib/reflect --arguments '&#123;"memberType":"operation"&#125;'
  bd call sys/packages/asbuilt/getIssue --arguments '&#123;"id":"bd-a1b"&#125;'
  bd call /sys/packages/asbuilt/getIssue --arg id=bd-a1b


```
bd call <operation> [--arguments '<json object>'] [--arg name=value ...] [flags]
```

**Flags:**

```
      --arg stringArray      one argument as name=value, its value a string (repeatable; wins over an --arguments member of the same name)
      --arguments string     a JSON object whose members are the call's arguments
      --named-arguments      send arguments as a named JSON object in one attempt
      --output-mode string   text (shape-aware), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text
```
