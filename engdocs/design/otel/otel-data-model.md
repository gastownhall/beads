# OpenTelemetry Data Model

Last reviewed: 2026-11-17

Freshness source: `internal/telemetry/`, `internal/storage/dolt/store.go`,
`internal/compact/haiku.go`, `cmd/bd/find_duplicates.go`, and hook execution
code under `internal/hooks/` (plus `internal/storage/issueops/blocked_recheck_report.go`
and the tracker sync spans in `internal/tracker/engine.go`, which this schema
also covers).

Complete schema of all telemetry events emitted by Beads. Each event consists of:

1. **Span** (→ console (stderr) only, when `OTEL_TRACES_EXPORTER=console`; the legacy `BD_OTEL_STDOUT=true` translates to that — no remote/OTLP trace backend is wired) with full structured attributes
2. **Metric counter/histogram/gauge** (→ an OTLP HTTP receiver such as VictoriaMetrics, only when `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` or `OTEL_EXPORTER_OTLP_ENDPOINT` is set and `OTEL_METRICS_EXPORTER` selects `otlp`, its default; and/or the console when it selects `console`) for aggregation. There is no default endpoint: with no endpoint configured, metrics are not exported

Telemetry is hard opt-in: nothing is emitted unless `BD_OTEL_ENABLED=true` is set (a legacy `BD_OTEL_*` variable also activates it); standard `OTEL_*` variables on their own do not.

All command spans automatically carry `bd.command`, `bd.version`, `bd.args` from startup context; `bd.actor` is added after actor resolution.

**No issue content in any span (#8505).** Span attributes and events carry identifiers (issue ids, actors, issue types, config and slot keys, provenance refs, branch and remote names, the hook path), SQL text with its `?` placeholders, counts and durations, never issue content: no title, description, notes, label, comment, reason, search text, commit message or hook output. Some identifiers repeat what the user typed (an issue id, an `--actor` value, a `bd kv set` key, a provenance ref, a branch name); `bd.args` never carries an argument or a flag value. `TestEmbeddedTelemetryExportCarriesNoIssueContent` (`cmd/bd/telemetry_export_e2e_test.go`) runs a representative set of content-bearing verbs with the console exporters and fails on any marker in the export. Error messages are the exception: a failed span records the error text (`exception.message`, status description), which can quote the input that failed.

---

## Metric Naming Convention

OTel SDK names use **dot notation** internally. The name a backend stores depends on its OTLP translation settings, so treat the table below as the Prometheus-style result rather than a contract. Prometheus' OTLP receiver produces it by default, and VictoriaMetrics produces it when started with `-opentelemetry.usePrometheusNaming`: dots become underscores, counters gain `_total` (not doubled when the name already ends in `_total`), a `ms` unit becomes `_milliseconds`, a `{…}` annotation unit adds no suffix, and each histogram is exposed as `_bucket`, `_sum` and `_count` series. By default VictoriaMetrics stores the OTLP names as is (`bd.storage.operations`, queried as `{__name__="bd.storage.operations"}`); with `-usePromCompatibleNaming` it only replaces the dots with underscores.

| Code name (SDK) | Prometheus-style name |
|-----------------|-------------------------------|
| `bd.storage.operations` | `bd_storage_operations_total` |
| `bd.storage.operation.duration` | `bd_storage_operation_duration_milliseconds_{bucket,sum,count}` |
| `bd.storage.errors` | `bd_storage_errors_total` |
| `bd.issue.count` | `bd_issue_count` |
| `bd.db.retry_count` | `bd_db_retry_count_total` |
| `bd.db.lock_wait_ms` | `bd_db_lock_wait_ms_milliseconds_{bucket,sum,count}` |
| `bd.db.circuit_trips` | `bd_db_circuit_trips_total` |
| `bd.db.circuit_rejected` | `bd_db_circuit_rejected_total` |
| `bd.ai.input_tokens` | `bd_ai_input_tokens_total` |
| `bd.ai.output_tokens` | `bd_ai_output_tokens_total` |
| `bd.ai.request.duration` | `bd_ai_request_duration_milliseconds_{bucket,sum,count}` |

---

## Event Index

| Event | Category | Status |
|-------|----------|--------|
| `bd.command.<name>` | CLI | ✅ Implemented |
| `storage.<Method>` | Storage (direct) | ✅ Implemented |
| `storage.<Role>.<Method>` | Storage (issueops surface) | ✅ Implemented |
| `dolt.*` | Dolt Backend | ✅ Implemented |
| `doltserver.*` | Server Lifecycle | 🔲 Roadmap (Tier 1) |
| `hook.exec` | Hooks | ✅ Implemented (span only) |
| `anthropic.messages.new` | AI | ✅ Implemented |
| `tracker.*` | Tracker sync | ✅ Implemented (span only) |

---

## 1. Identity Hierarchy

### 1.1 Instance

The outermost grouping: the OTel **resource** attached to every span and metric, built once in `telemetry.Init` (`buildResource`) from the service identity, the SDK host and process detectors, and the environment.

| Attribute | Type | Description |
|---|---|---|
| `service.name` | string | `"bd"` (overridable with `OTEL_SERVICE_NAME`) |
| `service.version` | string | Current bd version string |
| `host.name` | string | System hostname (`resource.WithHost`). Laptops are often named after their user; override it with `OTEL_RESOURCE_ATTRIBUTES=host.name=...` |
| `process.pid`, `process.executable.name`, `process.runtime.name` / `.version` / `.description` | various | SDK process detectors, listed one by one in `buildResource` (not `resource.WithProcess`) |
| *(any)* | string | Extra `key=value` pairs from `OTEL_RESOURCE_ATTRIBUTES` (`resource.WithFromEnv`), which can also override the above |

No `os.*` detector is installed.

**No command line on the resource (fixed in #8222).** The resource is attached to every metric export and span, so it never carries `process.command_args` (the raw `os.Args`, which can hold credentials, issue titles and search text; `bd.args` carries only the command path and flag names, §2), `process.executable.path` or `process.owner`. `resource.WithProcess()` would add all three, so `buildResource` names its process detectors instead; `TestBuildResource_NeverCarriesCommandLine` pins this.

### 1.2 Command

Each `bd` command execution generates a span with full context.

| Attribute | Type | Source |
|---|---|---|
| `bd.command` | string | Subcommand name (`create`, `list`, `show`, etc.) |
| `bd.version` | string | Current bd version string |
| `bd.args` | string | Command path and the names of the flags set (no values, §2) |
| `bd.actor` | string | Actor identity — set after actor resolution (may lag span start) |

---

## 2. CLI Command Events

### `bd.command.<name>`

Emitted once per `bd` subcommand execution. Anchors all subsequent events for that command. The span name is `bd.command.` + command name (e.g. `bd.command.create`).

| Attribute | Type | Description |
|---|---|---|
| `bd.command` | string | Subcommand name |
| `bd.version` | string | bd version |
| `bd.args` | string | The command path below the root, then the long name of every flag set on the command line, sorted: `bd create "title" -d "text" -q` records `create --description --quiet`. Built by `commandTelemetryArgs` from the command cobra parsed, not from `os.Args`, so no positional argument or flag value (title, description, notes, label, comment, search text, credential) appears, and a value shaped like a flag is not read as one (#8505). The resource carries no command line (§1.1) |
| `bd.actor` | string | Actor identity (set after actor resolution) |

---

## 3. Storage Events

`telemetry.WrapStorage` (`InstrumentedStorage`) instruments the methods of the core storage interface and every issueops role accessor: it emits `storage.<Method>` spans and, through the role decorators in `internal/telemetry/`, `storage.<Role>.<Method>` spans (e.g. `storage.IssueReader.Ready`, `storage.ReadyClaimer.ClaimNext`, `storage.Sweeper.Sweep`). The `DoltStorage` capability sub-interfaces (version control, history, sync, and so on) pass through unwrapped; they are covered by the `dolt.*` spans in §4 instead. The tables below are representative examples; the complete list is the inventory at the end of this section.

**Metric labels.** The span carries `db.operation` plus the method's request attributes (`bd.issue.id`, `bd.actor`, `bd.issue.type`, `bd.config.key`, ...). Content is never a request attribute: the search text (`bd.query`), label names (`bd.label`, `bd.label.old`, `bd.label.new`) and commit messages (`db.commit_msg`, which can quote a `bd batch -m` message or a propagated label) were dropped from the spans in #8505, and `TestStorageSpansCarryNoIssueContent` pins it. The three `bd.storage.*` metrics (`operations`, `operation.duration`, `errors`) carry `db.operation` and nothing else (`InstrumentedStorage.op` / `done`). Request attributes are per-request values: as metric labels they would make one series per value, run into the SDK's per-metric cardinality limit (2000 attribute sets, the rest folded into `otel.metric.overflow`) and send issue ids, actor names and config keys to the metrics receiver. Result attributes set later on the span (`bd.result.count`, etc.) are not metric labels either. The attribute tables below describe the spans.

### `storage.CreateIssue`

Emitted when an issue is created.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"CreateIssue"` |
| `bd.issue.type` | string | Issue type (`task`, `epic`, `merge-request`, etc.) |
| `bd.actor` | string | Actor creating the issue |

### `storage.UpdateIssue`

Emitted when an issue is updated.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"UpdateIssue"` |
| `bd.issue.id` | string | Issue ID being updated |
| `bd.update.count` | int | Number of fields being updated |
| `bd.actor` | string | Actor updating the issue |

### `storage.GetIssue`

Emitted when an issue is retrieved.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"GetIssue"` |
| `bd.issue.id` | string | Issue ID being retrieved |

### `storage.SearchIssues`

Emitted when searching for issues.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"SearchIssues"` |
| `bd.result.count` | int | Number of results returned |

The search text is not recorded (it was `bd.query` before #8505). `SearchIssuesWithCounts`, `SearchIssueIDs` and `SearchIssueSummaries` carry the same two, each with its own `db.operation`.

### `storage.GetReadyWork`

Emitted when querying for ready work.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"GetReadyWork"` |
| `bd.result.count` | int | Number of ready issues returned |

### `storage.GetBlockedIssues`

Emitted when querying for blocked issues.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"GetBlockedIssues"` |
| `bd.result.count` | int | Number of blocked issues returned |

### `storage.RunInTransaction`

Emitted when executing a transaction.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"RunInTransaction"` |

`storage.RunInIssueLifecycleTransaction` carries the same attribute. Neither records the commit message, which can quote user content (`bd batch -m <message>`, the label in `bd label propagate`); it was `db.commit_msg` before #8505.

### `storage.GetStatistics`

Besides its span, a successful call records the `bd.issue.count` gauge once per status (`status` = `open`, `in_progress`, `closed`, `deferred`). This is the only place the gauge is recorded.

### Naming rule and complete inventory

Every storage span is named `storage.` + the operation name, and carries that
same bare name in the `db.operation` attribute
(`internal/telemetry/storage.go`, `InstrumentedStorage.op`). The sections above
detail the highest-traffic spans; the rest follow the identical shape, so they
are inventoried here rather than repeated.

There are two families.

**Direct storage operations** — `storage.<Method>`, one per storage method
(78 spans):

```
AddDependency AddIssueComment AddLabel CloseIssue CloseIssueChecked
CountDependencies CountDependents CountEvents CountIssueComments CountIssues
CountIssuesByGroup CreateIssue CreateIssues DeleteIssue GetAllConfig
GetAllEventsSince GetBlockedIssues GetConfig GetConfigByPrefix GetDependencies
GetDependenciesWithMetadata GetDependencyTree GetDependents
GetDependentsWithMetadata GetEpicsEligibleForClosure GetEvents GetIssue
GetIssueByExternalRef GetIssueComments GetIssueCommentsPage GetIssuesByIDs
GetIssuesByLabel GetLabels GetLocalMetadata GetProvenanceByRef
GetProvenanceEvents GetReadyWork GetReadyWorkWithCounts
GetReadyWorkWithCountsAndTotal GetStatistics ImportMemory IterAllEventsSince
IterBlockedIssues IterDependenciesWithMetadata IterDependentsWithMetadata
IterEvents IterIssueComments IterIssues IterReadyWork IterWisps ListWisps
MergeMetadata MergeSlotAcquire MergeSlotCheck MergeSlotCreate MergeSlotRelease
RecordProvenanceEvent RemoveDependency RemoveLabel RenameLabel ReopenIssue
RunInIssueLifecycleTransaction RunInTransaction SearchDescendants
SearchIssueIDs SearchIssues
SearchIssueSummaries SearchIssuesWithCounts SetConfig SetLocalMetadata
SlotClear SlotGet SlotSet UnclaimIssue UnclaimIssueIfAssignee UpdateIssue
UpdateIssueChecked UpdateIssueType
```

`AddDependencyWithOptions` and `RemoveDependencyWithOptions` reuse the `AddDependency` / `RemoveDependency` names, so 80 methods emit the 78 direct names.

**Issueops role operations** — `storage.<Role>.<Method>`, emitted when a caller
goes through the guarded issueops surface instead of calling storage directly
(48 spans):

```
BatchApplier.ApplyBatch BatchCloser.CloseBatch BatchCreator.CreateBatch
BatchGetter.GetMany BlockedLister.ListBlocked
BlockingAnnotator.AnnotateBlocking Bootstrapper.Bootstrap Commenter.AddComment
Counter.Count Counter.CountByGroup CycleDetector.DetectCycles Deleter.Delete
DependencyEditor.AddDependencies DependencyEditor.RemoveDependency
EdgeReader.ReadEdges GraphCounter.CountEdges Heartbeater.Heartbeat
InitVerifier.VerifyIdentity IssueClaimer.Claim IssueOperations.Close
IssueOperations.Create IssueOperations.Reopen IssueOperations.Update
IssueReader.Get IssueReader.List IssueReader.Ready IssueRelations.Related
LeaseReclaimer.Reclaim Memories.Forget Memories.List Memories.Recall
Memories.Remember MetadataCAS.CompareAndSetKey MoleculeStepper.Advance
Querier.Query ReadyClaimer.ClaimNext ReadyCounter.CountReady
Releaser.Release StatsReporter.AssigneeStats StatsReporter.Stats
Sweeper.Sweep TreeWalker.WalkTree VersionReconciler.ReconcileVersion
VersionReconciler.RecordedVersion WorkspaceConfig.GetSetting
WorkspaceConfig.ListSettings WorkspaceConfig.SetSetting
WorkspaceConfig.UnsetSetting
```

`storage.GetConfigByPrefix` fires only when a caller holds the instrumented
store: `cmd/bd` discovers the prefix reader with `storage.UnwrapStore`, which
peels past this layer, so on that path no span is emitted.

The two families do **not** double-count. The role decorators wrap the
*uninstrumented* store (`InstrumentedStorage.IssueLifecycle` calls `Unwrap()`
before wrapping), so one logical operation through the issueops front door emits
its role span only — not a second `storage.<Method>` span beneath it. A create
via issueops is one `storage.IssueOperations.Create`; a create via direct
storage is one `storage.CreateIssue`. Operation counts, durations and errors
are therefore comparable across both paths, per `db.operation`.

---

## 4. Dolt Backend Events

**Shared attributes**: every `dolt.*` span carries the fixed attribute set from `doltSpanAttrs()` — `db.system` (string, `"dolt"`), `db.readonly` (bool, whether the store is read-only), and `db.server_mode` (bool, currently always `true`). The tables below list only each span's additional attributes.

### `dolt.query`

Emitted for each SQL read query via `queryContext()`.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"query"` |
| `db.statement` | string | SQL statement (truncated to 300 chars) |

### `dolt.exec`

Emitted for each SQL write statement via `execContext()`.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"exec"` |
| `db.statement` | string | SQL statement (truncated to 300 chars) |

### `dolt.query_row`

Emitted for single-row queries via `queryRowContext()`.

| Attribute | Type | Description |
|---|---|---|
| `db.operation` | string | `"query_row"` |
| `db.statement` | string | SQL statement (truncated to 300 chars) |

### `dolt.commit`

Emitted for DOLT_COMMIT operations. Carries only the shared `doltSpanAttrs()` (see the note at the top of this section). No span carries the commit message (§3, #8505).

### `dolt.push`

Emitted for DOLT_PUSH operations. The span name is `dolt.push`, or `dolt.force_push` for force pushes.

| Attribute | Type | Description |
|---|---|---|
| `dolt.remote` | string | Remote being pushed to |
| `dolt.branch` | string | Branch being pushed |

### `dolt.pull`

Emitted for pull operations: a fetch of the remote branch, then a `DOLT_MERGE` of its tracking ref. bd never runs `DOLT_PULL`, whose merge message records the remote URL (bd-e2q8zs).

| Attribute | Type | Description |
|---|---|---|
| `dolt.remote` | string | Remote being pulled from |
| `dolt.branch` | string | Branch being pulled |

### `dolt.merge`

Emitted for DOLT_MERGE operations.

| Attribute | Type | Description |
|---|---|---|
| `dolt.merge_branch` | string | Branch being merged |
| `dolt.conflicts` | int | Conflict count (set when conflicts are detected) |

### `dolt.merge_with_strategy`

Emitted for `bd vc merge --strategy` merges (pinned-connection merge/resolve/commit sequence).

| Attribute | Type | Description |
|---|---|---|
| `dolt.merge_branch` | string | Branch being merged |
| `dolt.merge_strategy` | string | Conflict-resolution strategy (`ours` or `theirs`) |
| `dolt.conflicts` | int | Conflict count (set when conflicts are detected) |

### `dolt.branch`

Emitted for DOLT_BRANCH operations.

| Attribute | Type | Description |
|---|---|---|
| `dolt.branch` | string | Branch name |

### `dolt.checkout`

Emitted for DOLT_CHECKOUT operations.

| Attribute | Type | Description |
|---|---|---|
| `dolt.branch` | string | Branch being checked out |

---

## 5. Dolt Server Events (Roadmap — not yet implemented)

`internal/doltserver/` has no OTel imports. The events below are planned for Tier 1.

### `doltserver.start` *(planned)*

| Attribute | Type | Description |
|---|---|---|
| `port` | int | Port server is listening on |
| `data_dir` | string | Path to Dolt data directory |
| `pid` | int | Process ID of server |

### `doltserver.stop` *(planned)*

| Attribute | Type | Description |
|---|---|---|
| `pid` | int | Process ID of stopped server |
| `reason` | string | Stop reason (`graceful`, `forced`, `idle_timeout`, `crash`) |

---

## 6. Hooks Events

### `hook.exec`

Emitted for hook execution, as a root span (hooks run asynchronously, so the span has no parent). **Span only** — no metric counters or histograms exist for hooks. Duration aggregation is a Tier 3 roadmap item. On js/wasm builds hook execution is unsupported: the span is still emitted, and it ends with an error status (`hook execution is not supported on js/wasm`).

| Attribute | Type | Description |
|---|---|---|
| `hook.event` | string | Event type: `create`, `update` or `close` (the only hook events, run from `.beads/hooks/on_create`, `on_update`, `on_close`) |
| `hook.path` | string | Path to the hook script |
| `bd.issue_id` | string | ID of triggering issue |

Stdout/stderr are added as span **events** (not attributes), each only when non-empty:
- `hook.stdout` event: `bytes` (int, how much the script wrote to stdout)
- `hook.stderr` event: `bytes` (int, how much the script wrote to stderr)

The output text is not recorded: a hook receives the issue as JSON on stdin and often echoes or logs it (#8505; it was the `output` attribute, truncated to 1024 bytes, before).

---

## 7. AI Events

Emitted by the compaction engine (`bd compact`) via `internal/compact/haiku.go`, and by duplicate detection (`bd find-duplicates --method ai`) via `cmd/bd/find_duplicates.go`. Both use the Anthropic SDK with Anthropic-compatible credentials from `ANTHROPIC_API_KEY`, `MINIMAX_API_KEY`, or `ai.api_key`.

> **Note**: Only `compact/haiku.go` records to the `bd.ai.*` OTel metric instruments. `find_duplicates.go` records token counts and duration as span attributes only.

### `anthropic.messages.new`

One span per bd AI request. The `bd.ai.operation` attribute distinguishes the two callers. In `compact` the span covers bd's whole retry loop (`internal/compact/haiku.go:161`), not a single attempt; in `find_duplicates` it covers one `Messages.New` call.

| Attribute | Type | Description |
|---|---|---|
| `bd.ai.model` | string | Model used (default `ai.model` is `"claude-haiku-4-5-20251001"`; a MiniMax key defaults to `MINIMAX_MODEL` or `"MiniMax-M2"`) |
| `bd.ai.operation` | string | `"compact"` or `"find_duplicates"` |
| `bd.ai.input_tokens` | int | Input tokens consumed |
| `bd.ai.output_tokens` | int | Output tokens generated |
| `bd.ai.attempts` | int | Number of attempts, including retries (`compact` only) |
| `bd.ai.batch_size` | int | Candidate pairs evaluated (`find_duplicates` only) |
| `bd.ai.duration_ms` | float | Request duration in ms (`find_duplicates` only; `compact` records the `bd.ai.request.duration` metric instead) |

**Retry policy.** bd's own loop (compact only): exponential backoff from 1 s (1 s, 2 s, 4 s), up to 4 attempts (1 initial + up to 3 retries, `maxRetries = 3`), on HTTP 429, 5xx, and network timeout errors. Context cancellation and deadline expiry are not retried. Below that, neither caller sets `option.WithMaxRetries`, so the Anthropic SDK's default (`MaxRetries = 2`) also retries each `Messages.New` internally: a compact request can make up to 12 HTTP requests under one span, and `find_duplicates`, which has no bd-level loop, up to 3. SDK-internal retries are invisible to bd's telemetry.

---

## 7a. Tracker Sync Events

Emitted by the external-tracker sync engine (`internal/tracker/engine.go`, used by the `bd ado`, `bd github`, `bd gitlab`, `bd jira`, `bd linear` and `bd notion` integrations). **Span only.**

| Span | Attributes |
|---|---|
| `tracker.sync` | `sync.tracker` (string), `sync.pull`, `sync.push`, `sync.dry_run` (bool); on completion `sync.pulled`, `sync.pushed`, `sync.conflicts`, `sync.created`, `sync.updated`, `sync.skipped`, `sync.errors` (int) |
| `tracker.pull` | `sync.tracker`, `sync.dry_run`; on completion `sync.created`, `sync.updated`, `sync.skipped` |
| `tracker.push` | `sync.tracker`, `sync.dry_run`; on completion of a per-issue push `sync.created`, `sync.updated`, `sync.skipped`, `sync.errors`. A batch push (`bd notion`, and `bd linear` except under `--dry-run`) returns before setting them |
| `tracker.detect_conflicts` | `sync.tracker`; `sync.conflicts` |

---

## 8. Metrics Reference

| Metric (code name) | Type | Unit | Labels | Status |
|--------|------|------|--------|--------|
| `bd.storage.operations` | Counter | — | `db.operation` only | ✅ Implemented |
| `bd.storage.operation.duration` | Histogram | `ms` | `db.operation` only | ✅ Implemented |
| `bd.storage.errors` | Counter | — | `db.operation` only | ✅ Implemented |
| `bd.issue.count` | Gauge | — | `status` | ✅ Implemented (recorded on `GetStatistics`) |
| `bd.db.retry_count` | Counter | `{retry}` | — | ✅ Implemented |
| `bd.db.lock_wait_ms` | Histogram | `ms` | — | 🔲 Registered, not recorded |
| `bd.db.circuit_trips` | Counter | `{trip}` | — | ✅ Implemented |
| `bd.db.circuit_rejected` | Counter | `{request}` | — | ✅ Implemented |
| `bd.db.serialization_errors` | Counter | `{error}` | — | ✅ Implemented |
| `bd.write_retries_total` | Counter | `{retry}` | `type` (`serialization` \| `connection`) | ✅ Implemented |
| `bd.db.post_tx_commit_dropped` | Counter | `{commit}` | — | ✅ Implemented |
| `bd.db.blocked_recheck_dropped` | Counter | `{recheck}` | — | ✅ Implemented |
| `bd.db.ignored_tx_fresh_pool` | Counter | `{tx}` | — | ✅ Implemented |
| `bd.db.conn_acquire_ms` | Histogram | `ms` | — | ✅ Implemented |
| `bd.db.pool_wait_count` | Counter | `{wait}` | — | ✅ Implemented |
| `bd.db.pool_wait_ms` | Histogram | `ms` | — | ✅ Implemented |
| `bd.db.pool_open` | Observable gauge | `{connection}` | — | ✅ Implemented |
| `bd.db.pool_in_use` | Observable gauge | `{connection}` | — | ✅ Implemented |
| `bd.db.pool_idle` | Observable gauge | `{connection}` | — | ✅ Implemented |
| `bd.db.pool_max_open` | Observable gauge | `{connection}` | — | ✅ Implemented |
| `bd.claim_verify_lost_total` | Counter | `{write}` | `op` (`claim` \| `unclaim` \| `guarded-update` \| `ready-claim`) | ✅ Implemented |
| `bd.claim_verify_recovered_total` | Counter | `{write}` | `op`, `outcome` | 🔲 Registered, not recorded |
| `bd.ai.input_tokens` | Counter | `{token}` | `bd.ai.model` | ✅ Implemented (compact only) |
| `bd.ai.output_tokens` | Counter | `{token}` | `bd.ai.model` | ✅ Implemented (compact only) |
| `bd.ai.request.duration` | Histogram | `ms` | `bd.ai.model` | ✅ Implemented (compact only) |

The `bd.storage.*` metrics carry `db.operation` only, never the span's request attributes (§3; pinned by `TestStorageMetricsCarryOnlyTheOperation`).

The four `bd.db.pool_*` gauges are registered once per process (`poolSet` in `internal/storage/dolt/store.go`): a store's pool joins the set on open and leaves it in `Close`. With stores open they report the sum over the open pools; with none open, the pools closed since the last open, at their stats when they closed, so a short command, which closes its store before `telemetry.Shutdown` exports, still reports its pool. Pinned by `TestPoolGaugesReportEveryOpenStore` and `TestRegisterPoolGaugesTracksEachStoreUntilClose`. Duration histograms and `*_ms` attributes are fractional milliseconds (`telemetry.Milliseconds`).

---

## 9. Recommended Indexed Attributes

```
host.name, bd.command, bd.version, bd.actor, db.operation, db.statement,
bd.issue.id, bd.issue.type, hook.event, hook.path, bd.ai.model, bd.ai.operation,
sync.tracker
```

---

## 10. Configuration and Backend

Environment variables, backend compatibility, Dolt system tables, and roadmap are documented in [otel-architecture.md](otel-architecture.md) to avoid duplication.

Key variables: `BD_OTEL_ENABLED=true` (master switch) plus the standard SDK vars — `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` (or the generic `OTEL_EXPORTER_OTLP_ENDPOINT`), `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` (reserved; no log exporter is installed), `OTEL_TRACES_EXPORTER=console`, `OTEL_METRICS_EXPORTER` (comma-separated `otlp`/`console`/`none`, unset = `otlp`), `OTEL_SERVICE_NAME`/`OTEL_RESOURCE_ATTRIBUTES`, and `OTEL_SDK_DISABLED=true` (forces telemetry off even with `BD_OTEL_ENABLED=true`). Console metrics flush every 15 s, OTLP metrics every 30 s. The legacy `BD_OTEL_METRICS_URL`/`BD_OTEL_LOGS_URL`/`BD_OTEL_STDOUT` trio is deprecated but still honored: each is translated to its `OTEL_*` equivalent with a stderr deprecation warning (commit `1cf7490c7`, #3859).

---

## Appendix: Source Reference Audit

Audited against **`main` @ `3a068dbef8`** (2026-11-07). All line numbers below refer to that commit.

Every metric name, span name, and attribute listed in this document is backed by a specific source location. This table exists to prevent documentation drift and to make re-verification straightforward after code changes. Paths are relative to the directory in the section heading unless given in full.

### Metrics (`internal/telemetry/storage.go`, `internal/storage/dolt/`, `internal/compact/haiku.go`)

| Metric (SDK name) | Type | Source |
|-------------------|------|--------|
| `bd.storage.operations` | Counter | `storage.go:47`; recorded in `op` (`storage.go:82`) |
| `bd.storage.operation.duration` | Histogram | `storage.go:50`; recorded in `done` (`storage.go:89`) |
| `bd.storage.errors` | Counter | `storage.go:54`; recorded in `done` |
| `bd.issue.count` | Gauge | `storage.go:57`; recorded at `storage.go:587-590` (`GetStatistics`) |
| `bd.db.retry_count` | Counter | `store.go:992`; recorded at `store.go:912` |
| `bd.db.lock_wait_ms` | Histogram | `store.go:996` — registered; `.Record()` not called anywhere |
| `bd.db.circuit_trips` | Counter | `store.go:1000`; recorded at `store.go:961,1347,4518` |
| `bd.db.circuit_rejected` | Counter | `store.go:1004`; recorded at `store.go:888,901,1298,2180` |
| `bd.db.serialization_errors` | Counter | `store.go:1008`; recorded at `store.go:1322,1335`, `ephemeral_routing.go:502` |
| `bd.write_retries_total` | Counter | `store.go:1012`; recorded at `store.go:1323,1336,1343`, `ephemeral_routing.go:503` (`type=serialization\|connection`) |
| `bd.db.post_tx_commit_dropped` | Counter | `store.go:1016`; recorded at `store.go:1466`, `transaction.go:409`, `issue_operations_tx.go:99`, `blocked_recheck_raw.go:68` |
| `bd.db.conn_acquire_ms` | Histogram | `store.go:1020`; recorded at `transaction.go:215` |
| `bd.db.pool_wait_count` | Counter | `store.go:1024`; recorded at `transaction.go:222` |
| `bd.db.pool_wait_ms` | Histogram | `store.go:1028`; recorded at `transaction.go:224` |
| `bd.claim_verify_lost_total` | Counter | `store.go:1032`; recorded at `claim_verify.go:208`, `issues.go:448` |
| `bd.claim_verify_recovered_total` | Counter | `store.go:1036` — registered; `.Add()` not called anywhere |
| `bd.db.ignored_tx_fresh_pool` | Counter | `store.go:1040`; recorded at `transaction.go:449` |
| `bd.db.pool_open` / `pool_in_use` / `pool_idle` / `pool_max_open` | Observable gauge | `store.go:1053,1061,1069,1077` (`registerPoolGauges`, called at `store.go:2560`) |
| `bd.db.blocked_recheck_dropped` | Counter | `internal/storage/issueops/blocked_recheck_report.go:17`; recorded at `:37` |
| `bd.ai.input_tokens` | Counter | `haiku.go:145`; recorded at `haiku.go:195` |
| `bd.ai.output_tokens` | Counter | `haiku.go:149`; recorded at `haiku.go:196` |
| `bd.ai.request.duration` | Histogram | `haiku.go:153`; recorded at `haiku.go:197` |

### Spans and attributes

| Span name | Attributes | Source |
|-----------|-----------|--------|
| `bd.command.<name>` | `bd.command`, `bd.version`, `bd.args` (command path and flag names) | built in `cmd/bd/command_telemetry.go` (`startCommandSpan`/`commandSpanAttrs`/`commandTelemetryArgs`), called from `cmd/bd/main.go:1425` |
| `bd.command.<name>` | `bd.actor` (added later) | `cmd/bd/main.go:1988` |
| *(resource)* | `service.name`, `service.version`, `host.name`, `process.pid` / `.executable.name` / `.runtime.*`, `OTEL_RESOURCE_ATTRIBUTES` | `internal/telemetry/telemetry.go:147-161` (`buildResource`) |
| `storage.<op>` / `storage.<Role>.<Method>` (all methods) | `db.operation` + method-specific attrs | `internal/telemetry/storage.go:76-84` (role decorators throughout `internal/telemetry/`) |
| `dolt.query` | `db.operation="query"`, `db.statement` + `doltSpanAttrs()` | `store.go:1725` |
| `dolt.exec` | `db.operation="exec"`, `db.statement` + `doltSpanAttrs()` | `store.go:1616` |
| `dolt.query_row` | `db.operation="query_row"`, `db.statement` + `doltSpanAttrs()` | `store.go:1754` |
| *(all `dolt.*`)* | `db.system`, `db.readonly`, `db.server_mode` | `store.go:1090-1102` (`doltSpanAttrs`); `db.statement` truncation at `store.go:1106` (`spanSQL`) |
| `dolt.commit` | `doltSpanAttrs()` only | `store.go:4063` |
| `dolt.push` / `dolt.force_push` | `dolt.remote`, `dolt.branch` | `store.go:5319-5327` |
| `dolt.pull` | `dolt.remote`, `dolt.branch` | `store.go:5434-5438` |
| `dolt.merge` | `dolt.merge_branch`; `dolt.conflicts` | `store.go:6326`; conflicts at `store.go:6348` |
| `dolt.merge_with_strategy` | `dolt.merge_branch`, `dolt.merge_strategy`; `dolt.conflicts` | `store.go:6373`; conflicts at `store.go:6401` |
| `dolt.branch` | `dolt.branch` | `store.go:6287-6290` |
| `dolt.checkout` | `dolt.branch` | `store.go:6304-6307` |
| `hook.exec` | `hook.event`, `hook.path`, `bd.issue_id` | `internal/hooks/hooks_unix.go:31`, `hooks_windows.go:30`, `hooks_wasm.go:20` |
| `hook.exec` events | `hook.stdout` / `hook.stderr` with `bytes` only | `internal/hooks/hooks_otel.go` (`addHookOutputEvents`) |
| `anthropic.messages.new` | `bd.ai.model`, `bd.ai.operation` | `haiku.go:161-166` |
| `anthropic.messages.new` | `bd.ai.input_tokens`, `bd.ai.output_tokens`, `bd.ai.attempts` | `haiku.go:199-203` |
| `anthropic.messages.new` | `bd.ai.batch_size`; `bd.ai.input_tokens`, `bd.ai.output_tokens`, `bd.ai.duration_ms` (find_duplicates) | `cmd/bd/find_duplicates.go:498-502`; `find_duplicates.go:520-524` |
| `tracker.sync` / `tracker.detect_conflicts` / `tracker.pull` / `tracker.push` | `sync.*` | `internal/tracker/engine.go:179, 286, 354, 1226` |
