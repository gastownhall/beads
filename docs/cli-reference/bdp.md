---
title: "bd bdp"
description: "Experimental: the BDP primitives, one command each, against any BDP service"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc bdp`.

Experimental: the BDP primitives, one command each, as the BDP CLI specifies
them (bdp-cli.md in gastownhall/bdp). Each command sends only its primitive
to the BDP service and prints the service's answer, so it works against any
BDP scope, not only bd serve.

The target is --scope &lt;url&gt; when given, otherwise the BDP service this
workspace is connected to (bd connect &lt;url&gt; --protocol bdp).

Reads: get (alias show), list, revisions. Writes: create, put, update (alias patch),
delete. Operations and channels: call and pull, which bd call and bd pull
are the top-level aliases of.

Output (--output-mode): text (the default: a table for a list, a property
view for one resource), json (pretty) or raw (compact JSON). --json is raw.
Change the default with the bdp.output-mode setting: for every workspace,
'output-mode: json' under 'bdp:' in ~/.config/bd/config.yaml; for one
workspace that has a config.yaml, 'bd config set bdp.output-mode json'; or
the BD_BDP_OUTPUT_MODE environment variable.

Exit status: 0 ok; 3 the service does not offer the primitive; 4 the service
refused the request (a 4xx); 5 anything else, including a request bd refused
before sending. call and pull keep bd call's and bd pull's: 1, not 5, for a
request bd could not make.

```
bd bdp [command]
```

**Flags:**

```
      --output-mode string   text (shape-aware), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text
      --scope string         the BDP scope, by URL (default: the BDP service this workspace is connected to)
```

## bd bdp call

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
bd bdp call <operation> [--arguments '<json object>'] [--arg name=value ...] [flags]
```

**Flags:**

```
      --arg stringArray    one argument as name=value, its value a string (repeatable; wins over an --arguments member of the same name)
      --arguments string   a JSON object whose members are the call's arguments
      --named-arguments    send arguments as a named JSON object in one attempt
```

## bd bdp create

create: a new resource (BDP create, POST /-/create). The service picks
the id unless --id (exact) or --id-prefix (a fresh id under the prefix) asks
for one, and answers with the new resource's pinned ref.

The body is built from --properties and --set-property, the metadata from
--metadata and --set-metadata; a key set twice is refused.

Examples:
  bd bdp create --type note --set-property title=Hello --set-property pinned=true
  bd bdp create --type issue/task --id issues/demo/t-1 --properties '&#123;"title":"Try BDP","priority":2&#125;'

```
bd bdp create --type <type> [--properties <json>] [--set-property K=V ...] [flags]
```

**Flags:**

```
      --authority string           the package the type belongs to, as a bare ref such as pkg/issue
      --id string                  ask for this exact path id
      --id-prefix string           ask for a fresh id under this prefix
      --idempotency-key string     a key that makes a repeat of this create return the first one's answer
      --metadata string            a JSON object whose keys are set in the metadata
      --properties string          a JSON object whose keys are set in the body
      --set-metadata stringArray   set one metadata key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --set-property stringArray   set one body key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --type string                the resource's type path, such as issue/task (required)
```

## bd bdp delete

delete: retire a resource (BDP delete, DELETE /&#123;id&#125;), minting its
tombstone revision. It needs --force, unless --dry-run asks only what a delete
would do. --cascade also retires the resources that structurally depend on it.

Examples:
  bd bdp delete notes/hello --dry-run
  bd bdp delete notes/hello --force --if-revision r4

```
bd bdp delete <id> --force [flags]
```

**Flags:**

```
      --cascade               also retire the resources that structurally depend on it
      --dry-run               report what a delete would do, and do nothing
      --force                 retire the resource
      --if-revision string    write only if the resource is at this revision (If-Match)
      --precondition string   write only if the resource matches this filter, a JSON array of conditions
```

## bd bdp get

get: one resource (BDP get, GET /&#123;id&#125;), by its path id, such as
collections/article/ask-the-wonk. ID@REV reads that revision, and bd checks
that the service answered it.

--include, --omit and --expand project the resource (a selector). When the
service advertises a selector on get, bd sends it; otherwise bd applies
--include and --omit to the answer itself, and refuses --expand, which only
the service can do.

Examples:
  bd bdp get collections/article/ask-the-wonk
  bd bdp get issues/team-a/bd-42@r3 --output-mode json
  bd bdp get collections/article/ask-the-wonk --include /body/title

```
bd bdp get <id>[@<rev>] [flags]
```

**Aliases:** show

**Flags:**

```
      --expand stringArray    inline this named reference (repeatable); needs the service's selector
      --include stringArray   keep only this subtree, a JSON Pointer (repeatable); id and type stay
      --omit stringArray      drop this subtree, a JSON Pointer (repeatable); id and type stay
      --select string         the whole selector as JSON, {"include":[...],"omit":[...],"expand":[...]}
```

## bd bdp list

list: the scope's current resources (BDP list, GET /-/list), one page at a
time. The answer is a page, &#123;items, cursor, head&#125;: items are the resources,
and cursor, when present, resumes after this page (--cursor). Without
--limit the service bounds the page by its own maxLimit.

--where is a Filter, the flat conjunction of conditions list takes, as JSON.
--include, --omit and --expand project each item (a selector). When the
service advertises a selector on list, bd sends it; otherwise bd applies
--include and --omit to the answer itself, and refuses --expand, which only
the service can do.

Examples:
  bd bdp list
  bd bdp list -n 20 --output-mode text
  bd bdp list --where '[&#123;"kind":"isType","type":"issue"&#125;]'
  bd bdp list --include /body/title
  bd bdp list --scope https://example.com/bdp --cursor &lt;cursor&gt;

```
bd bdp list [flags]
```

**Flags:**

```
      --cursor string         resume after this cursor, the one a previous page printed
      --expand stringArray    inline this named reference (repeatable); needs the service's selector
      --include stringArray   keep only this subtree of each item, a JSON Pointer (repeatable); id and type stay
  -n, --limit int             cap the page at this many resources
      --omit stringArray      drop this subtree of each item, a JSON Pointer (repeatable); id and type stay
      --select string         the whole selector as JSON, {"include":[...],"omit":[...],"expand":[...]}
      --where string          a Filter as JSON: a list of conditions, all of which must hold
```

## bd bdp pull

Experimental: read a channel of the BDP service this workspace is connected
to (bd connect &lt;url&gt; --protocol bdp) as a live stream, with BDP pull on
&lt;channel&gt;/-/pull and the sse transport. The channel defaults to sys/changes,
the scope's changefeed. Each event is printed as it arrives, until the stream
ends or you interrupt bd.

  --after &lt;cursor&gt;  resume after this cursor (exclusive); for bd serve's
                    changefeed the cursor is an event's sequence number

Output (--output-mode): text (the default: one line per event, its
ordinal, time, kind and subject), raw (each event as one line of compact
JSON, as sent; --json is raw) or json (each event pretty). The
bdp.output-mode setting changes the default (see bd bdp --help).

Exit status: 0 the stream ended or was interrupted; 3 the service has no such
channel or does not offer pull; 4 the service refused the request; 1 bd could
not open the stream.

Examples:
  bd pull
  bd pull --after 120
  bd pull sys/changes

```
bd bdp pull [channel] [flags]
```

**Flags:**

```
      --after string   resume after this cursor (exclusive)
```

## bd bdp put

put: create or wholly replace the resource at a path id (BDP put,
PUT /&#123;id&#125;). put is a full-state write, not a merge: the body is exactly what
--properties and --set-property build, and a key left out is gone. To change
some keys and keep the rest, use update.

--if-revision writes only over that revision; --if-absent writes only if
nothing is there (create-if-absent); --precondition writes only if the
resource matches a filter.

Examples:
  bd bdp put notes/hello --type note --set-property title=Hello
  bd bdp put notes/hello --type note --properties '&#123;"title":"Hi"&#125;' --if-revision r3

```
bd bdp put <id> --type <type> [--properties <json>] [--set-property K=V ...] [flags]
```

**Flags:**

```
      --authority string           the package the type belongs to, as a bare ref such as pkg/issue
      --if-absent                  write only if nothing is at the id (If-None-Match: *)
      --if-revision string         write only if the resource is at this revision (If-Match)
      --metadata string            a JSON object whose keys are set in the metadata
      --precondition string        write only if the resource matches this filter, a JSON array of conditions
      --properties string          a JSON object whose keys are set in the body
      --set-metadata stringArray   set one metadata key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --set-property stringArray   set one body key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --type string                the resource's type path, such as issue/task (required)
```

## bd bdp revisions

revisions: one resource's history (BDP revisions,
GET /&#123;id&#125;/-/revisions), by its path id, one page at a time. The answer is a
page, &#123;items, cursor, head&#125;, as list answers: items are the revisions, a
deleted resource's last one a tombstone (retired, no body), and cursor, when
present, resumes after this page (--cursor). The id names the resource, not
a revision, so ID@REV is refused; read one revision with bd bdp get ID@REV.

Only a scope that keeps revisions (revisionModel versioned) offers
revisions; any other refuses it capability-not-supported (exit 3).

--include, --omit and --expand project each revision (a selector). When the
service advertises a selector on revisions, bd sends it; otherwise bd
applies --include and --omit to the answer itself, and refuses --expand,
which only the service can do.

Examples:
  bd bdp revisions notes/hi
  bd bdp revisions notes/hi -n 5 --output-mode json
  bd bdp revisions notes/hi --include /body/title
  bd bdp revisions notes/hi --cursor &lt;cursor&gt;

```
bd bdp revisions <id> [flags]
```

**Flags:**

```
      --cursor string         resume after this cursor, the one a previous page printed
      --expand stringArray    inline this named reference (repeatable); needs the service's selector
      --include stringArray   keep only this subtree of each revision, a JSON Pointer (repeatable); id and type stay
  -n, --limit int             cap the page at this many revisions
      --omit stringArray      drop this subtree of each revision, a JSON Pointer (repeatable); id and type stay
      --select string         the whole selector as JSON, {"include":[...],"omit":[...],"expand":[...]}
```

## bd bdp update

update: change part of a resource (BDP patch, PATCH /&#123;id&#125;). Every
modifier lowers to one root-addressed JSON Patch:

  --properties J          --metadata J           set each of the object's keys
  --replace-properties J  --replace-metadata J   replace the whole sub-tree
  --set-property K=V      --set-metadata K=V     set one key (repeatable)
  --unset-property K      --unset-metadata K     remove one key (repeatable)
  --patch-properties A    --patch-metadata A     an RFC 6902 patch, its paths
                                                 rebased under /body or /metadata

Key modifiers compose, but a key touched twice is refused; --replace-* and
--patch-* are each exclusive with every other modifier on their sub-tree.
--patch is a raw, root-addressed patch (/body/..., /metadata/..., /type,
/authority), exclusive with all of them.

Guards: --if-revision (If-Match), --precondition (a filter), and
--expect-property K=V / --expect-metadata K=V, each a JSON Patch test
prepended to the patch, so the write is refused if the value differs.

Examples:
  bd bdp update notes/hello --set-property title=Hi --unset-property draft
  bd bdp update notes/hello --set-property status=closed --expect-property status=open
  bd bdp update notes/hello --patch '[&#123;"op":"replace","path":"/type","value":"note/archived"&#125;]'

```
bd bdp update <id> [modifiers] [flags]
```

**Aliases:** patch

**Flags:**

```
      --expect-metadata stringArray   refuse the write unless metadata key K is V, K=V (repeatable)
      --expect-property stringArray   refuse the write unless body key K is V, K=V (repeatable)
      --if-revision string            write only if the resource is at this revision (If-Match)
      --metadata string               set each key of this JSON object in the metadata
      --patch string                  a raw root-addressed RFC 6902 patch; exclusive with the other modifiers
      --patch-metadata string         an RFC 6902 patch whose paths are under /metadata
      --patch-properties string       an RFC 6902 patch whose paths are under /body
      --precondition string           write only if the resource matches this filter, a JSON array of conditions
      --properties string             set each key of this JSON object in the body
      --replace-metadata string       replace the whole metadata with this JSON object
      --replace-properties string     replace the whole body with this JSON object
      --set-metadata stringArray      set one metadata key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --set-property stringArray      set one body key, K=V (repeatable); V is JSON when it parses as JSON (2, true, "2", [..], {..}), otherwise a string
      --unset-metadata stringArray    remove one metadata key (repeatable)
      --unset-property stringArray    remove one body key (repeatable)
```
