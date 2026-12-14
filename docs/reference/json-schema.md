---
title: JSON Output Schema Contract
description: The stable JSON output contract for bd --json commands, covering the schema_version envelope, per-command fields, and consumer guidelines.
---

Last reviewed: 2026-11-08

Freshness source: `cmd/bd/output.go`, `cmd/bd/errors.go`, and
`cmd/bd/protocol/json_contract_test.go`.

All `bd` commands that support `--json` output can wrap their response in
a uniform envelope by setting `BD_JSON_ENVELOPE=1`. This will become the
default format in v2.0.

## Migration Guide

### Opt in to the envelope format

```bash
export BD_JSON_ENVELOPE=1
```

### Envelope format (BD_JSON_ENVELOPE=1, default in v2.0)

Every `--json` command wraps output as:

```json
{"schema_version": 1, "data": <original-payload>}
```

The original payload is untouched inside `.data` — no type corruption,
no field injection. Works identically for objects, arrays, and maps.

When a `--limit`-truncated listing runs in envelope mode (currently wired
for `bd ready`), the envelope also carries a `pagination` key:

```json
{"schema_version": 1, "data": [...], "pagination": {"returned": 10, "total": 42, "truncated": true}}
```

`total` is omitted when unknown; the whole `pagination` key is absent when
the result was not truncated. Legacy mode keeps the stderr text hint instead.

### Updating consumers

```bash
# Before (legacy):
bd list --json | jq '.[0].id'
bd show beads-abc --json | jq '.[0].title'

# After (envelope):
bd list --json | jq '.data[0].id'
bd show beads-abc --json | jq '.data[0].title'

# Version check (object commands, e.g. create):
bd create "Example" --json | jq '.schema_version'
```

### Timeline

- **Current release**: Legacy format is default. Set `BD_JSON_ENVELOPE=1` to opt in.
  A deprecation notice is printed to stderr when `--json` is used without the env
  var — but only when stderr is a terminal, and at most once per invocation, so
  scripts capturing stderr will not see it.
- **v2.0**: Envelope becomes the default. `BD_JSON_ENVELOPE=0` available as
  temporary escape hatch for one release cycle.

## Schema Version

Current version: **1**

The `schema_version` field is an integer that increments when:
- Fields are added, renamed, or removed
- Output structure changes (e.g., nesting depth)
- Field types change (e.g., string to integer)

Additive changes (new optional fields) do NOT bump the version.

## Output Formats

### Envelope mode (BD_JSON_ENVELOPE=1)

All commands emit a uniform envelope:

```json
{
  "schema_version": 1,
  "data": {
    "id": "beads-abc",
    "title": "Example issue",
    "status": "open"
  }
}
```

Arrays are wrapped the same way:

```json
{
  "schema_version": 1,
  "data": [
    {"id": "beads-abc", "title": "First"},
    {"id": "beads-def", "title": "Second"}
  ]
}
```

### Legacy mode (default, until v2.0)

### Object commands (create, ping, etc.)

Commands that return a single result emit a JSON object with
`schema_version` as a top-level field alongside the data:

```json
{
  "schema_version": 1,
  "id": "beads-abc",
  "title": "Example issue",
  "status": "open",
  "priority": 1,
  "issue_type": "task",
  "created_at": "2026-04-20T12:00:00Z"
}
```

### List commands (list, ready, search, stale, show, close, update, etc.)

Commands that return one or more issues emit a raw JSON array — including
`show`, `close`, and `update`, which return one element per requested ID.
Array output carries no top-level `schema_version` field:

```json
[
  {"id": "beads-abc", "title": "First", ...},
  {"id": "beads-def", "title": "Second", ...}
]
```

### Error output

With `--json` active, a failing command reports its error either as JSON or
as plain text, depending on the command and the failure. JSON errors go to
stderr from some commands and to stdout from others, in this shape:

```json
{
  "schema_version": 1,
  "error": "issue not found: beads-xyz",
  "code": "not_found"
}
```

`code` and `hint` (a remediation suggestion) are both optional — only
`error` and `schema_version` are always present. In envelope mode
(`BD_JSON_ENVELOPE=1`) the error payload moves inside the envelope:
`{"schema_version": 1, "data": {"error": ..., "code": ..., "hint": ...}}`.

Many failures stay plain text on stderr even with `--json`, usually as
`Error: <message>`. Flag-parsing errors, `--readonly` refusals and the
migration freeze (below) are examples. A failure exits with code 1 unless its
command documents another code; for example, `bd update` exits 13 when every
failure is a stale `--if-assignee`/`--if-status` guard. Branch on the exit
code, not on whether JSON appeared.

A command refused by the proxied-server capability gate (for example
`bd branch` on a proxied-server workspace) emits a typed refusal on stdout
instead, also exiting 1, whose `{code, error, mutates}` members are a frozen
contract:

```json
{
  "schema_version": 1,
  "code": "proxy.branch.unsupported",
  "error": "...",
  "mutates": false,
  "reason": "design"
}
```

`code` is stable and safe to branch on; `error` is informative prose.
`mutates` is always `false` on a refusal. `reason` (`design` for a deliberate
refusal, `unimplemented` for one not routed yet) is additive: every refusal
from the capability registry carries it, as do `proxy.store.unrouted` and
`proxy.migrate.external_endpoint`, while runtime-state refusals such as
`proxy.migrate.invalid_state` omit it. Envelope mode moves the same members
under `data`.

A write refused because a migration freeze marker is active exits with code
**14** and prints a plain-text refusal (naming the marker's path) to stderr,
even with `--json`. Treat exit 14 as "retry later", not as a generic failure.

## Field Contracts by Command

### bd list --json

Required fields per item:
- `id` (string): Issue ID (e.g., "beads-abc")
- `title` (string): Issue title
- `status` (string): open, in_progress, blocked, deferred, closed, pinned,
  hooked, or a configured custom status (`status.custom`)
- `priority` (number): 0-4
- `issue_type` (string): bug, feature, task, epic, chore, decision, message,
  molecule, gate, spike, story, milestone, the internal `event` type, or a
  type configured in `types.custom`
- `created_at` (string): RFC3339 timestamp
- `dependency_count` (number): How many outgoing `blocks` edges the issue
  has (the issues it is blocked by), whatever their status
- `dependent_count` (number): How many incoming `blocks` edges point at the
  issue (the issues it blocks), whatever their status
- `comment_count` (number): Comments on the issue

Optional fields:
- `description`, `owner`, `updated_at`, `closed_at`
- `labels` (string[]): Attached labels
- `dependencies` (object[]): Dependency records of every type
- `parent` (string|null): Parent issue ID

The two dependency counts are **blocks-only**. Edges of every other type
(parent-child, discovered-from, related, ...) are not counted: an epic whose
dependents are all parent-child children reports `dependent_count: 0`, and the
`dependencies` array can hold more records than `dependency_count` because it
carries every type. `bd show --json` reuses both names for every edge type, so
the two commands can report different numbers for the same issue by design.
Neither command's count is the number of *open* dependents; see the Consumer
Guidelines below before gating automation on one.

### bd ready --json

Same schema as `bd list --json`. Items are filtered to unblocked issues only.
Each item includes `dependency_count`, `dependent_count`, `comment_count`,
and optional `parent` fields. The dependency counts are the same blocks-only
cardinalities as list's: outgoing and incoming `blocks` edges, whatever their
status. In envelope mode a `--limit`-truncated result
adds the envelope-level `pagination` key (see the envelope section above).

### bd blocked --json

Returns issues that are blocked by unresolved dependencies.
Each item includes all standard issue fields plus:
- `blocked_by_count` (number): Number of blocking dependencies
- `blocked_by` (string[]): IDs of blocking issues

### bd show --json

Returns a top-level JSON array with one element per requested ID; items do
not carry `schema_version` (this shape is pinned by a contract test — a
change here is a breaking wire change). Same required fields as list
items, plus:
- `description` (string)
- `acceptance_criteria` (string)
- `revision` (string): guarded-write optimistic-concurrency token, an opaque
  decimal string compared by equality and echoed back verbatim; always present,
  including a legacy `"0"`
- `dependencies` (object[]): Full dependency records
- `dependency_count` (number): How many issues this one depends on over
  every edge type, whatever their status: one per distinct far end, so an edge
  held in both dependency planes counts once. Edges whose far end has no local
  row are counted and reported in `unresolvable_dependencies`
- `dependent_count` (number): How many issues depend on this one over every
  edge type, whatever their status, counted the same way. Use
  `--include-dependents` for the records themselves
- `comments` (object[]): Comment thread — present only with `--include-comments`;
  the default response returns `comment_count` only (count-only, be-ijck6q)
- `comments_omitted` (boolean, optional): `true` only when `comment_count` is
  nonzero and `comments` was left out of the response (no `--include-comments`).
  Absent when comments were included or when there are none to omit (ga-clgh)
- `gated_by` (object[], optional): The gates actively blocking this issue, each
  `{id, type, reason}` — the gate bead to resolve, its await condition (`human`,
  `timer`, `gh:run`, `gh:pr`, `bead`, or `gate` when it carries none), and the
  reason recorded at creation. A gate counts when it is reached over a `blocks`
  or `conditional-blocks` edge, is itself neither closed nor pinned, and the
  issue is neither closed nor pinned; a `waits-for` edge onto a gate does not
  count, because that leg of the readiness rule is a fanout over the gate's
  children rather than a status test. Absent when nothing gates the issue.
  DERIVED, not stored: `status` is unaffected, and a nonempty list means
  `bd ready` withholds the issue on a gate's account. The converse does not
  hold: only the issue's own edges count, so a child of a gated parent, which
  `bd ready` also withholds because a blocked parent blocks its children,
  carries no `gated_by`

Show's `dependency_count` and `dependent_count` share their names with the
`bd list` / `bd ready` fields but not their meaning: show counts every edge
type, list and ready count `blocks` edges only.

### bd show --head --json

Returns the same top-level array, one element per requested ID, with each
element cut down to a short view of a long issue. An element has the fields
of `bd show --json`, with these differences:
- `description`, `design` and `acceptance_criteria` are absent
- `notes` (string): the last 1 KB of the field, cut on a line start where one
  is near and never inside a character; absent when the field is empty
- `comments` (object[]): the last 3 comments, returned without
  `--include-comments` (which `--head` refuses); absent when the issue has
  none. `--comments-tail N` changes the count and `0` keeps them all.
  `comment_count` is still the count of all comments, and `comments_omitted`
  is not set
- `dependencies` (object[]): each record reduced to its identity fields, as
  with `--brief-deps`
- `withheld` (object): what the view left out. Always present, with every
  member present, so its presence tells the short view from a full record,
  and all five are `0` for an issue the view shows whole:
  - `description_bytes`, `design_bytes`, `acceptance_criteria_bytes`
    (number): the size of each absent field
  - `notes_bytes` (number): the size of the earlier notes that were cut off
  - `comments` (number): how many older comments were left out

The view is cut from the answer that
`bd show --json --include-comments --brief-deps` reads, so it adds no
parameter to the read contract or the HTTP API. The output is short; the read
still fetches every comment.

### bd close --json

Returns a top-level JSON array with one entry per closed issue, in the order
the IDs were given; an issue that was already closed is reported too. Each
entry is the closed issue (`status` is `closed`, with `closed_at` and
`close_reason`) without its `dependencies`, plus two optional members present
only when that close completed a molecule (see
[Molecules](/workflows/molecules)):
- `auto_closed_molecule` (object, optional): The molecule root the close also
  closed, as an issue object whose `close_reason` is `all steps complete`
- `molecule_auto_close_refusal` (string, optional): Why the molecule root
  stayed open — for example an open blocker on the root, or a root someone
  else has claimed. Human-readable prose; the step's close itself succeeded

When one command closes several steps of the same molecule, only the first
of their entries carries these members.

With `--suggest-next`, `--continue`, or `--claim-next`, the output is an
object instead: the array moves under `closed`, beside `unblocked` (issue
array), `continue` (`closed_step`, `next_step`, `auto_advanced`,
`molecule_complete`, `molecule_id`), or `claimed` (issue) respectively. When
the flag has nothing to report, the plain array is returned.

### `import --json`

Returns a summary object when `--json` is active. `source`, `created` and
`skipped` are always present; every other member is omitted when it is zero,
empty or false.

`created`, `updated` and `unchanged` say how rows compare with local state, not
which rows were written. The "compared fields" below are the issue's own content
fields (status, priority, title, description and so on), not its labels,
comments or dependencies.

- `source` (string): File path or "stdin"
- `created` (number): Rows that create an issue
- `updated` (number, optional): Rows for an existing issue that have a strictly
  newer `updated_at` and differ in a compared field, or have no `updated_at`.
  With `--allow-stale`, every row for an existing issue
- `unchanged` (number, optional): Rows for an existing issue that are not counted
  in `updated` or skipped. A real import still writes some of them, such as a
  newer row with no differing compared field; same-timestamp rows it proves a
  write would not change are left out
- `skipped` (number): Stale rows skipped. With `--dry-run` it also includes
  `--dedup` matches
- `dedup_skipped` (number, optional): Issues skipped by `--dedup` title match
- `memories` (number, optional): Memory records imported
- `ids` (string[], optional): On a real import, the IDs of the rows written,
  including updated rows and written `unchanged` rows, so it can be longer than
  `created`. With `--dry-run`, only the IDs that would be created
- `updated_issues` (object[], optional): Per-issue summary of what an update changed
- `tie_kept_local_ids` (string[], optional): Rows with the same `updated_at` as
  the local issue and a differing compared field. The local fields are kept,
  labels, comments and dependencies still merge, and the row counts as
  `unchanged`. Not reported with `--allow-stale`
- `stale_skipped_ids` (string[], optional): Rows older than the local issue, skipped
- `retired_ids` (string[], optional): Rows not written because a retention sweep
  retired their ID; not counted in `created` or `skipped`
- `skipped_dependencies` (string[], optional): Dependency edges not written, such
  as one with a missing target or one that would form a cycle, each as
  `issue -> target: reason`
- `dry_run` (boolean, optional): Present (`true`) only when `--dry-run` was active

### bd export --json

Outputs JSONL (one JSON object per line), not wrapped in an envelope.
Each line is a self-contained issue or memory record, discriminated by
`_type` (`"issue"` / `"memory"`). Export lines do **not** carry
`schema_version` — that field belongs to the `--json` command envelope,
not to the interchange stream. The interchange's own version marker is the
optional `_schema` header record (`{"_schema":"beads-jsonl/1"}`), which
readers skip.

Issue records carry `dependency_count` and `dependent_count` with the
`bd list --json` meaning: outgoing and incoming `blocks` edges, summed over
both dependency planes, not every edge type.

Issue records carry an optional `wisp_plane` boolean: the explicit
wisps-plane marker. Export stamps it on rows that live in the wisps table
when the row flags alone cannot prove the plane (a `no_history: true` record
is otherwise ambiguous — an unpromoted no-history wisp and a promoted one
look identical). Import routes the storage plane by this marker, never by
`no_history`: marker absent means the durable issues table. The marker is a
fresh key rather than a reuse of the legacy `wisp` boolean so that older
readers, which do not know it, degrade to flag routing instead of importing
marked rows as ephemeral (purge-eligible and export-excluded). The v0.35–
v0.37 `wisp` key — those streams' spelling of `ephemeral` — is still honored
as a read-side legacy alias.

## Consumer Guidelines

1. **Check `schema_version`** on object output. If the version is
   higher than expected, log a warning but attempt to parse anyway
   (additive changes are backward-compatible).

2. **For list commands**, parse the output as a JSON array directly.

3. **Ignore unknown fields**. New fields may be added without bumping
   the schema version.

4. **Use `--json` flag**, not `--format json`. The `--json` flag is
   the stable contract; `--format` is for human-readable variants.

5. **Pick the dependency count that answers your question.** No `--json`
   count is a number of open dependents: each is an unfiltered cardinality
   across every status.
   - `bd list`, `bd ready` and `bd export` rows count `blocks` edges only.
   - `bd show <ids...> --json` counts every edge type, all statuses.
   - For the dependents that are not closed, list them and filter by status:

     ```bash
     deps=$(bd dep list "$id" --direction=up --json) || exit
     printf '%s\n' "$deps" | jq '[.[] | select(.status != "closed")] | length'
     ```

     Each record carries the dependent's `status` and its `dependency_type`.
     The predicate means non-closed: `open`, `in_progress`, `blocked`,
     `deferred`, `pinned`, `hooked` and custom statuses all count, so compare
     against the exact statuses you mean if "open" is literal. Keep the
     `|| exit`: without it a failed command reads as an empty list and the
     count as 0. The listing omits a dependent that has no local issue row
     (an edge recorded from another database), so it is not a count of edge
     rows, and it is not an atomic check: a dependent added or reopened after
     the read is not seen by a sweep that acts on it.
   - Over HTTP, `GET /v0/beads/dependencies:count` (`countDependencyEdges`)
     with `direction=in` and explicit `status` filters counts dependents per
     issue; omit `type` to count every edge type. It takes at most 100
     `issue_id` values per call, and reports an unknown id as `missing: true`
     with `count: 0`: treat that as no answer for the id, not a usable zero.
     It sums edge rows across both dependency planes rather than
     deduplicating them, so it can exceed `bd show`'s count.
