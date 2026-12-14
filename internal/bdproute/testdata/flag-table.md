<!-- Generated from internal/bdproute (donnabox/beads). Do not edit by hand. -->

### `bd show`: one `get`

19 flags: 5 primitive, 9 client only, 1 issue projection, 2 stdlib, 1 issue, 1 not portable.

| Flag | Kind | Needs | What it is |
|---|---|---|---|
| `--include-comments` | primitive | `get.selector` | expand=comments on the one get |
| `--include-dependents` | primitive | `get.relationships` | the inbound relationships clause on the one get, which bd show asks for by default |
| `--no-inbound` | primitive |  | leaves relationships, or one direction of them, off the one get |
| `--no-outbound` | primitive |  | leaves relationships, or one direction of them, off the one get |
| `--no-relationships` | primitive |  | leaves relationships, or one direction of them, off the one get |
| `--brief-deps` | client only |  | display, or how the id is spelled |
| `--comments-tail` | client only |  | display, or how the id is spelled |
| `--head` | client only |  | display, or how the id is spelled |
| `--id` | client only |  | display, or how the id is spelled |
| `--local-time` | client only |  | display, or how the id is spelled |
| `--long` | client only |  | display, or how the id is spelled |
| `--output-mode` | client only |  | how the answer is printed: text, markdown, json or raw |
| `--short` | client only |  | display, or how the id is spelled |
| `--watch` | client only |  | display, or how the id is spelled |
| `--children` | issue projection | `get.selector` | expand of a computed children projection, which Issue does not declare yet |
| `--refs` | stdlib | `stdlib/graph` | a reverse lookup or thread walk: the standard library's graph |
| `--thread` | stdlib | `stdlib/graph` | a reverse lookup or thread walk: the standard library's graph |
| `--current` | issue | an operation no package declares yet | the actor's active issue: claim state plus what this client last touched |
| `--as-of` | not portable |  | a Dolt commit; the portable form is ID@REV |

### `bd list`: one `list`

69 flags: 48 primitive, 8 client only, 7 issue projection, 4 stdlib, 1 issue, 1 not portable.

| Flag | Kind | Needs | What it is |
|---|---|---|---|
| `--all` | primitive |  | the limit, or lifting a default condition |
| `--assignee` | primitive | `list.conditions.compare` | `--where 'assignee=VALUE'` |
| `--brief` | primitive |  | a selector omit, which bd applies to the answer itself when the service has no selector |
| `--closed-after` | primitive | `list.conditions.compare` | `--where 'closedAt>VALUE'` |
| `--closed-before` | primitive | `list.conditions.compare` | `--where 'closedAt<VALUE'` |
| `--created-after` | primitive | `list.conditions.compare` | `--where '/createdAt>VALUE'` |
| `--created-before` | primitive | `list.conditions.compare` | `--where '/createdAt<VALUE'` |
| `--cursor` | primitive |  | the next page of an earlier list: the cursor alone, since the filter, the order and the selector travel only on the first request |
| `--defer-after` | primitive | `list.conditions.compare` | `--where 'deferUntil>VALUE'` |
| `--defer-before` | primitive | `list.conditions.compare` | `--where 'deferUntil<VALUE'` |
| `--deferred` | primitive | `list.conditions.has` | `--where 'has deferUntil'` |
| `--deps` | primitive | `list.selector` | expand=dependencies or expand=comments on the one list |
| `--desc-contains` | primitive | `list.conditions.matches` | `--where 'description matches VALUE'` |
| `--due-after` | primitive | `list.conditions.compare` | `--where 'dueAt>VALUE'` |
| `--due-before` | primitive | `list.conditions.compare` | `--where 'dueAt<VALUE'` |
| `--exclude-type` | primitive | `list.conditions.compare` | compare conditions that take more than the one value: a set, a type, a range, or a key with its value |
| `--external-contains` | primitive | `list.conditions.matches` | `--where 'externalRef matches VALUE'` |
| `--external-ref` | primitive | `list.conditions.compare` | `--where 'externalRef=VALUE'` |
| `--format` | primitive | `list.selector` | expand=dependencies or expand=comments on the one list |
| `--has-metadata-key` | primitive | `list.conditions.has` | a has condition on the metadata key named |
| `--id` | primitive | `list.conditions.compare` | compare conditions that take more than the one value: a set, a type, a range, or a key with its value |
| `--include-all-types` | primitive |  | the limit, or lifting a default condition |
| `--include-comments` | primitive | `list.selector` | expand=dependencies or expand=comments on the one list |
| `--include-ephemeral` | primitive |  | the limit, or lifting a default condition |
| `--include-gates` | primitive |  | the limit, or lifting a default condition |
| `--include-infra` | primitive |  | the limit, or lifting a default condition |
| `--include-templates` | primitive |  | the limit, or lifting a default condition |
| `--limit` | primitive |  | the limit, or lifting a default condition |
| `--metadata-field` | primitive | `list.conditions.compare` | compare conditions that take more than the one value: a set, a type, a range, or a key with its value |
| `--mol-type` | primitive | `list.conditions.compare` | `--where 'molType=VALUE'` |
| `--no-assignee` | primitive | `list.conditions.missing` | `--where 'missing assignee'` |
| `--notes-contains` | primitive | `list.conditions.matches` | `--where 'notes matches VALUE'` |
| `--overdue` | primitive | `list.conditions.compare` | compare conditions that take more than the one value: a set, a type, a range, or a key with its value |
| `--pinned` | primitive | `list.conditions.compare` | `--where 'pinned=true'` |
| `--priority` | primitive | `list.conditions.compare` | `--where 'priority=VALUE'` |
| `--priority-max` | primitive | `list.conditions.compare` | `--where 'priority<=VALUE'` |
| `--priority-min` | primitive | `list.conditions.compare` | `--where 'priority>=VALUE'` |
| `--reverse` | primitive | `list.sort` | list's sort where the service advertises it, else the standard library's query |
| `--skip-labels` | primitive |  | a selector omit, which bd applies to the answer itself when the service has no selector |
| `--sort` | primitive | `list.sort` | list's sort where the service advertises it, else the standard library's query |
| `--spec` | primitive | `list.conditions.compare` | compare conditions that take more than the one value: a set, a type, a range, or a key with its value |
| `--status` | primitive | `list.conditions.compare` | compare conditions that take more than the one value: a set, a type, a range, or a key with its value |
| `--title` | primitive | `list.conditions.matches` | `--where 'title matches VALUE'` |
| `--title-contains` | primitive | `list.conditions.matches` | `--where 'title matches VALUE'` |
| `--type` | primitive | `list.conditions.compare` | compare conditions that take more than the one value: a set, a type, a range, or a key with its value |
| `--updated-after` | primitive | `list.conditions.compare` | `--where '/provenance/committedAt>VALUE'` |
| `--updated-before` | primitive | `list.conditions.compare` | `--where '/provenance/committedAt<VALUE'` |
| `--where` | primitive |  | any test on any property; each needs the condition it becomes |
| `--flat` | client only |  | display, and client-side guards |
| `--long` | client only |  | display, and client-side guards |
| `--max-rows` | client only |  | display, and client-side guards |
| `--no-pager` | client only |  | display, and client-side guards |
| `--output-mode` | client only |  | how the answer is printed: text, markdown, json or raw |
| `--pretty` | client only |  | display, and client-side guards |
| `--tree` | client only |  | display, and client-side guards |
| `--watch` | client only |  | display, and client-side guards |
| `--exclude-label` | issue projection |  | contains, containsAny, excludes or missing, once labels projects values instead of references |
| `--label` | issue projection |  | contains, containsAny, excludes or missing, once labels projects values instead of references |
| `--label-any` | issue projection |  | contains, containsAny, excludes or missing, once labels projects values instead of references |
| `--no-labels` | issue projection |  | contains, containsAny, excludes or missing, once labels projects values instead of references |
| `--no-parent` | issue projection |  | compare or missing on a computed parent projection, which Issue does not declare yet |
| `--parent` | issue projection |  | compare or missing on a computed parent projection, which Issue does not declare yet |
| `--wisp-type` | issue projection |  | compare on a wisp type, which no type in the issue package declares |
| `--empty-description` | stdlib | `stdlib/query` | an OR, or a pattern over each label: the standard library's query |
| `--label-pattern` | stdlib | `stdlib/query` | an OR, or a pattern over each label: the standard library's query |
| `--label-regex` | stdlib | `stdlib/query` | an OR, or a pattern over each label: the standard library's query |
| `--no-pinned` | stdlib | `stdlib/query` | an OR, or a pattern over each label: the standard library's query |
| `--ready` | issue | `issue/listReadyWork` | readiness is the issue package's definition |
| `--offset` | not portable |  | Core pages by cursor only |

### `bd create`: one `create`

46 flags: 24 primitive, 7 client only, 4 stdlib, 9 issue, 2 not portable.

| Flag | Kind | Needs | What it is |
|---|---|---|---|
| `--acceptance` | primitive |  | a member of create's body |
| `--append-notes` | primitive |  | a member of create's body |
| `--assignee` | primitive |  | a member of create's body |
| `--context` | primitive |  | a member of create's body |
| `--defer` | primitive |  | a member of create's body |
| `--description` | primitive |  | a member of create's body |
| `--design` | primitive |  | a member of create's body |
| `--due` | primitive |  | a member of create's body |
| `--estimate` | primitive |  | a member of create's body |
| `--event-actor` | primitive |  | a member of create's body |
| `--event-category` | primitive |  | a member of create's body |
| `--event-payload` | primitive |  | a member of create's body |
| `--event-target` | primitive |  | a member of create's body |
| `--external-ref` | primitive |  | a member of create's body |
| `--id` | primitive |  | a member of create's body |
| `--metadata` | primitive |  | a member of create's body |
| `--mol-type` | primitive |  | a member of create's body |
| `--notes` | primitive |  | a member of create's body |
| `--priority` | primitive |  | a member of create's body |
| `--skills` | primitive |  | a member of create's body |
| `--spec-id` | primitive |  | a member of create's body |
| `--title` | primitive |  | a member of create's body |
| `--type` | primitive |  | a member of create's body |
| `--wisp-type` | primitive |  | a member of create's body |
| `--allow-empty-description` | client only |  | where the text comes from, what is printed, or a client-side preview |
| `--body-file` | client only |  | where the text comes from, what is printed, or a client-side preview |
| `--design-file` | client only |  | where the text comes from, what is printed, or a client-side preview |
| `--dry-run` | client only |  | where the text comes from, what is printed, or a client-side preview |
| `--output-mode` | client only |  | how the answer is printed: text, markdown, json or raw |
| `--silent` | client only |  | where the text comes from, what is printed, or a client-side preview |
| `--stdin` | client only |  | where the text comes from, what is printed, or a client-side preview |
| `--deps` | stdlib | `stdlib/create` | edge resources that need the new issue's id, in the same commit |
| `--file` | stdlib | an operation no package declares yet | one issue per heading is many creates in one request, and no operation takes them yet |
| `--graph` | stdlib | an operation no package declares yet | many issues with edges among them: a batch whose items refer to each other (gastownhall/bdp#738) |
| `--labels` | stdlib | `stdlib/create` | label resources that need the new issue's id, in the same commit |
| `--ephemeral` | issue | an operation no package declares yet | the storage class is set by the service in Core |
| `--no-history` | issue | an operation no package declares yet | the storage class is set by the service in Core |
| `--no-inherit-labels` | issue | an operation no package declares yet | child id derivation, label inheritance, a fan-out gate or template lint: the issue package names these create operations and declares none |
| `--parent` | issue | an operation no package declares yet | child id derivation, label inheritance, a fan-out gate or template lint: the issue package names these create operations and declares none |
| `--status` | issue | `stdlib/create` | a plain member for an open status; creating in a done status needs the close fields too |
| `--storage-class` | issue | an operation no package declares yet | the storage class is set by the service in Core |
| `--validate` | issue | an operation no package declares yet | child id derivation, label inheritance, a fan-out gate or template lint: the issue package names these create operations and declares none |
| `--waits-for` | issue | an operation no package declares yet | child id derivation, label inheritance, a fan-out gate or template lint: the issue package names these create operations and declares none |
| `--waits-for-gate` | issue | an operation no package declares yet | child id derivation, label inheritance, a fan-out gate or template lint: the issue package names these create operations and declares none |
| `--force` | not portable |  | repository routing, or a database-prefix override |
| `--repo` | not portable |  | repository routing, or a database-prefix override |

### `bd update`: one `patch`

40 flags: 19 primitive, 5 client only, 5 stdlib, 11 issue.

| Flag | Kind | Needs | What it is |
|---|---|---|---|
| `--acceptance` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--await-id` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--clear-notes` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--description` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--design` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--due` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--estimate` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--external-ref` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--if-assignee` | primitive |  | a JSON Patch test in the same patch |
| `--if-revision` | primitive | `patch.ifRevision` | If-Match on the one patch |
| `--if-status` | primitive |  | a JSON Patch test in the same patch |
| `--metadata` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--notes` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--priority` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--set-metadata` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--spec-id` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--title` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--type` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--unset-metadata` | primitive |  | one JSON Patch operation on the body or the metadata |
| `--allow-empty-description` | client only |  | where the text comes from |
| `--body-file` | client only |  | where the text comes from |
| `--design-file` | client only |  | where the text comes from |
| `--output-mode` | client only |  | how the answer is printed: text, markdown, json or raw |
| `--stdin` | client only |  | where the text comes from |
| `--add-label` | stdlib | `stdlib/update` | label resources beside the issue, in the same commit |
| `--append-notes` | stdlib | `stdlib/update` | appending to a text field: JSON Patch cannot, and read-then-write is two requests |
| `--parent` | stdlib | `stdlib/update` | an edge resource beside the issue, in the same commit |
| `--remove-label` | stdlib | `stdlib/update` | label resources beside the issue, in the same commit |
| `--set-labels` | stdlib | `stdlib/update` | label resources beside the issue, in the same commit |
| `--assignee` | issue | `stdlib/update` | a live claim makes the assignee lease behavior |
| `--claim` | issue | `issue/claimIssue` | a claim lease |
| `--defer` | issue | `stdlib/update` | clearing a deferral restores readiness |
| `--ephemeral` | issue | an operation no package declares yet | a storage class change; the storage class is set by the service in Core |
| `--force` | issue | `stdlib/update` | who closed the issue, or overriding a close guard |
| `--history` | issue | an operation no package declares yet | a storage class change; the storage class is set by the service in Core |
| `--no-history` | issue | an operation no package declares yet | a storage class change; the storage class is set by the service in Core |
| `--persistent` | issue | an operation no package declares yet | a storage class change; the storage class is set by the service in Core |
| `--session` | issue | `stdlib/update` | who closed the issue, or overriding a close guard |
| `--status` | issue | `stdlib/update` | entering or leaving a done status is a close or a reopen |
| `--ttl` | issue | `issue/claimIssue` | a claim lease |

### `bd delete`: one `delete`

6 flags: 3 primitive, 2 client only, 1 issue.

| Flag | Kind | Needs | What it is |
|---|---|---|---|
| `--dry-run` | primitive | `delete.dryRun` | delete's own dryRun |
| `--force` | primitive |  | the confirmation gate, plus Core cascade=true: reap the edges that would otherwise block the delete |
| `--if-revision` | primitive | `delete.ifRevision` | If-Match on the one delete |
| `--from-file` | client only |  | where the ids come from |
| `--output-mode` | client only |  | how the answer is printed: text, markdown, json or raw |
| `--cascade` | issue | an operation no package declares yet | also delete the parent-child descendants; Core cascade reaps edges, never the issues at their far end |

### `bd history`: one `revisions`

3 flags: 1 primitive, 1 client only, 1 not portable.

| Flag | Kind | Needs | What it is |
|---|---|---|---|
| `--limit` | primitive |  | how many of the newest revisions to print: bd reads the whole history in its one revisions read and keeps the newest |
| `--output-mode` | client only |  | how the answer is printed: text, markdown, json or raw |
| `--events` | not portable |  | the database's own audit events; a BDP service's history is the resource's revisions |

### `bd query`: one `call`

9 flags: 1 primitive, 3 client only, 4 stdlib, 1 not portable.

| Flag | Kind | Needs | What it is |
|---|---|---|---|
| `--cursor` | primitive |  | the next page of an earlier query: one pull of its channel, by the channel and the cursor alone |
| `--long` | client only |  | display, or a check of the expression that sends nothing |
| `--output-mode` | client only |  | display, or a check of the expression that sends nothing |
| `--parse-only` | client only |  | display, or a check of the expression that sends nothing |
| `--all` | stdlib |  | closed issues too: one test fewer in the call's predicate |
| `--limit` | stdlib |  | the call's own limit: how many rows the reply holds |
| `--reverse` | stdlib |  | the call's own sort |
| `--sort` | stdlib |  | the call's own sort |
| `--offset` | not portable |  | a position in a result is its cursor's; a count of rows to skip is not sent |

### `bd export`: one `export`

13 flags: 6 primitive, 4 client only, 3 not portable.

| Flag | Kind | Needs | What it is |
|---|---|---|---|
| `--all` | primitive |  | leaves bd's default type tests off the one export's where: every resource, a true backup |
| `--cursor` | primitive |  | the next part of an earlier export: the cursor alone, since the filter travels only on the first request |
| `--include-infra` | primitive |  | leaves the infrastructure types in: fewer tests in the one export's where |
| `--limit` | primitive |  | export's own limit: how many records one answer holds |
| `--revisions` | primitive | `export.revisions` | export's own revisions: every revision, not the current state |
| `--where` | primitive |  | one test in the one export's where, written FIELD OP VALUE |
| `--no-memories` | client only |  | where the stream is written, or a note about a flag that is not sent |
| `--output` | client only |  | where the stream is written, or a note about a flag that is not sent |
| `--output-mode` | client only |  | accepted as the other routed commands take it, and changes nothing: an export is the service's own stream in every mode |
| `--verbose` | client only |  | where the stream is written, or a note about a flag that is not sent |
| `--exclude-owner` | not portable |  | who created an issue is in its provenance, which has no portable test yet |
| `--include-memories` | not portable |  | bd remember's records are the local store's own; on a service, --all exports whatever it holds |
| `--scrub` | not portable |  | bd's own heuristic for test records, run over the local store |
