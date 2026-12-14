---
extern.cli.mount: /
---

# asdesired: the operations bd's commands should call

This is the Stage 2 working file (donnabox/beads#392). It sits beside `asbuilt.lumen.md` and lists every bd command that touches the store, with the asbuilt (v0) operations it calls today. Each command becomes ONE package operation: one command, one round trip.

The list is measured, not hand-written, by `scripts/stage2-audit/` on donnabox/beads#392 (`replay.py`, then `analyze.py`, then `gen_asdesired.py`). Every command shape gc and its packs issue (the served corpus), plus probes for the commands the corpus misses, was replayed over BDP against `bd serve`, and a proxy recorded each call. `getContext` is left out: it opens nearly every command, and its replacement is designed separately (see *Before the first operation*).

## Ground rules (Donna, 2026-12-11)

This file ships in 7 days, so the rules are ruthless:
- **Everything goes in this file.** It holds the new definition of every operation and type this exercise touches, standard library and issue alike. `bdp-cli.lumen.md` holds the projection rules. Where things finally live is decided only after implementation proves this file out.
- **The package files are directional, not binding.** `stdlib`, `issue` and the rest hold real design decisions but are somewhat speculative. Start from them and adjust. Sticking closer to asbuilt than to them is fine.
- **No new primitives.**
- **Generalize the bulk import.** The v0 surface came in as `*Issue*` operations. The main job is finding which ones are really generic (issue → resource). A generic operation is a standard-library `<verb>Resources` operation; one that needs issue meaning stays issue-specific (`issueReady`).
- **Respect the five fine-tuned designs, and do them LAST:** `showResources` (was `showMany`, getMany), `listResources`, `deleteResources` (was `deleteMany`), `createResource` and `updateResource`. Create, get and update for Issue versus Resource is a hard problem; it is not front-loaded.
- **Easy wins first, to prime the pump:** `count` and `show`. `query` is not an early one.
- **Brianna owns the issue and dependency type hierarchy.** Start from `issue.lumen.md`'s types and copy them here; they are malleable.

## Open design work (Donna's review, 2026-12-12)

Donna reviewed every operation outside `issue/` and left the questions below. The design questions are open; the clear ones were applied in place:
- `duplicates`, `findDuplicates`, `edit` and `recomputeBlocked` moved to `issue`.
- `stdlib/delete` now matches Core's `delete`, over several refs.
- `graph`'s `--dot` and `--html` are printing-only.
- stdlib's about text says resource, not issue.

**Rule, from the review:** an operation in `stdlib` speaks of resources (or beads, where it is scoped to them), never issues. An about that still has to say "issue" is a sign the operation belongs in `issue`.

1. **Which resources a generic read sees.** *Decided 2026-12-12:* nothing is hidden by default, and one flag brings back the old filters (*Lists show everything*). Still open from this item: **a bd command that is a preset over a generic read.** Several commands look like a generic read with a fixed filter:
   - `bd types`: Donna would answer with the type refs, which is a `list` whose ids are prefixed `/sys/packages` and whose type is the type declaration's type;
   - `bd memories`: a `search` over memories;
   - `bd recall`: a `show` of one memory.

   If the CLI can bind a command to a generic operation with preset arguments, these need no operations of their own.
2. **create and update.** *Decided 2026-12-12:* a type registers its own create, update and delete; `stdlib`'s versions are generic and dispatch to them; at the CLI the type is the subcommand (*Type-owned writes*). The issue fields went into `issue/create` and `issue/update`, and the generic `body` and `set` are the open record behind `--properties`. Type-specific request metadata isn't needed (Donna, 2026-12-12).
3. **What a write returns.** `memory/remember` returns `rep<Memory>`, where Donna expected `{ ref<Memory>, title, body, status }`. Should every operation that returns `rep<T>` answer with that kind of summary instead?
4. **stdin, generically (G4).** Is there one generic way to read input from stdin, and should it use `call`'s argument structure? Today `extern.cli.source` fills one parameter from a file or stdin, per parameter. **Recommendation:** one generic form that reads the whole argument list from stdin in exactly the shape bd sends inside `call` (`{"arguments":[{"name":…,"value":…}]}`). Every operation would then take piped input without a hint, and a captured call replays verbatim. Per-parameter `source` stays for text fields like `--body-file`.
5. **Second pass.**
   - Dependencies versus generic relationships: `link`, `dep/*`, `children`, `orphans`, `relationships`. For `children`, parent/child either becomes a relationship on any resource, or it moves to `issue`. (`orphans` is something else, issues a commit names that are still open, and moved to `issue`.)
   - `export` and `import`: the Lumen-to-BDP projection has no JSONL output format.
   - `batch`, and `createGraph` once create is settled.
   - `lint`, which is ill-defined, though its signature is fine.
   - The data types.

## Decided, 2026-12-12: type-owned writes, and lists show everything

Donna's rulings, made with Chris on 2026-12-12. They answer *Open design work* items 1 and 2; what they leave open is at the end of this section.

### Type-owned writes

A type may name its own `create`, `update` and `delete` operations. That operation holds whatever the type needs on that write: an issue's close stamp and blocker checks, a plan's expansion into a graph of beads, and so on. The standard library stays generic, and the type's logic sits with the type.

- **The type registers them.** A type declaration carries `bdp.create`, `bdp.update` and `bdp.delete` metadata, each naming an operation path. A subtype inherits its supertype's registrations and may replace one. A type with no registration for a verb uses the generic operation. `reflect` reports the registrations with the type, so a client finds the operation without knowing the package.
  ```lumen
  ---bdp.create: issue/create
  ---bdp.update: issue/update
  type Issue is Bead { … }
  ```
- **The registered operation does the write.** It is not a hook around the generic write: it does the write and its side effects in one transaction, and answers as the generic operation does (a `rep` for create, one outcome per ref for update and delete).
- **It extends the generic signature.** A registered operation accepts every parameter of the generic operation, with the same meaning, and may add its own. A typed parameter sets the property of the same name (`title`, `priority`) exactly as the same member of `body` (create) or `set` (update) would; a parameter whose name differs from its property's names the property with `bdp.property`. Giving both the parameter and the member is `invalid-parameter`. A typed parameter's default applies only when neither it nor the member is given, so `bd create --properties '{"priority":1}'` does not collide with `--priority`'s default. So a caller that knows nothing about the type can always use the generic form.
- **The service MUST implement the type's behavior.** A call to `stdlib/create`, `stdlib/update` or `stdlib/delete` for a type that registers that verb runs the registered operation, with the arguments unchanged. A client MAY send `stdlib/create` and the others for any type and still get the type's behavior. A client MAY also call the registered operation directly (`call`), which is how bd sends a typed command line.
- **How the service dispatches several refs.** A ref's *effective* registration for a verb is its type's, else its nearest supertype's, else none.
  - `stdlib/update` and `stdlib/delete` group the refs by effective registration and call each registered operation once, with `refs` cut to its group (in the order given) and every other argument unchanged. Refs with no registration get the generic write. The answer holds one outcome per ref, in the request's order, whatever the grouping, so refs of different types mix freely.
  - Each ref is atomic on its own: its write and its side effects commit together or not at all. Nothing is atomic across refs; all-or-nothing is `batch`'s job.
  - A registered operation, whether the service or a client calls it, handles a ref whose effective registration is itself. A ref of a subtype that replaced it is handed on to the replacement with the same arguments: a replacement accepts every parameter of the operation it replaces, so nothing is lost, and dispatch only moves to a more specific type, so it never loops. Any other ref's outcome is `failed`, with `invalid-parameter`.
  - This is dispatch inside the service: the client sends one call and never fans out. bd sends `stdlib/update` and `stdlib/delete` for one ref as for many, so a single ref also gets its type's write; that replaces stdlib's *Single id or many* for update and delete.
- **Core's primitives are unchanged.** A raw `create`, `patch` or `delete` stays a plain write. The type's invariants still hold it: a raw `patch` that would leave an issue `closed` without `closedAt` is refused (`[issue-closed-requires-closed-at]`, Donna's 2026-12-09 ruling, kept 2026-12-12). Whether Core's primitives should dispatch too would be a Core change and is not proposed here.
- **What registers today:** `issue/Issue` registers `issue/create` and `issue/update` (*Changes to existing types*). Nothing registers a delete yet (open question 3).

### At the CLI: the type is the subcommand

- **`bd create <type> …`** resolves `<type>` to a type, then takes the signature of that type's registered create as its flags and help: `bd create task --help` shows `issue/create`'s parameters. `<type>` is a type word (`task`, which is `issue/Task`) or a type path. bd then calls the registered operation directly. For a type with no registered create, it calls `stdlib/create`, and `--properties` (a JSON object) is the body.
- **`bd create …` with no type** uses the scope's `defaultType` (bdp-cli §6.2: a package ships no default type). bd's workspaces set it to `issue/Task`, so `bd create "Fix the login bug" -p 1` works as it does today. A scope with no `defaultType` refuses a create with no type (`invalid-parameter`).
- **A first argument is a type only when it names one.** If it names a type the scope knows, it is the type; anything else is the default type's first positional argument, the title. `--title`, or `--` before the title, forces a title that happens to be a type word (`bd create -- bug`).
- **`bd update <ids> …`** takes the flags of the default type's registered update (`issue/update`). With only flags `stdlib/update` has (`--set`, `--unset`, `--if-revision`), bd sends `stdlib/update`, so each ref gets its own type's update. With a flag only `issue/update` has, bd sends `issue/update`, which answers `failed` for any ref that isn't an issue.
  - **An empty value clears.** bd lowers an empty value (`--due ''`, `--defer ''`, `--parent ''`) to `unset` of that property, so a typed parameter never carries an empty string. For `parent`, `unset` removes the parent edge.
  - **`--claim` and `--ttl` are `issue/update` parameters** (folded 2026-12-12), so `bd update a b --claim --priority 1` is one call: each issue is claimed and changed in one write.
- **`bd delete <ids> …`** has only `stdlib/delete`'s flags, so it always sends `stdlib/delete`, for one id as for many, and each ref gets its own type's delete.
- **The CLI hint is not in the vocabulary yet** (open question 5). Until it is, `issue/create` and `issue/update` carry hidden stand-in names (`create-issue`, `update-issue`), because two operations can't share a command and these have none of their own: `bd create` and `bd update` reach them through the type.

### Lists show everything

- **Nothing is hidden by default, on the wire or at the CLI.** Every list command (`bd list`, `query`, `count`, `search`, `stale`, `children`) answers every resource its `where` matches. Nothing is left out for its status, its type or being a template unless the caller asks. This changes bd's default: today `bd list` hides closed issues, templates, gates, infra types and wisps, and `bd query` hides closed issues.
- **The old behavior is one flag away.** The type publishes the filter bd used to apply, as data, so the wire stays generic and the client puts it into `where`. One flag, the same on every list command, applies it. Its design is open (open question 1); the strawman:
  - the type declares `extern.cli.defaultFilter`, a `QueryExpr`. For `issue/Issue` it is: not closed, not a template, not a gate, not an infra type, not a wisp;
  - `--default-filter` on any list command ANDs that filter into `where`. The filter comes from the type the command's filter flags come from (`extern.cli.filters.from`), or from the scope's `defaultType` on a command with no filter flags (`query`, `children`). Every list command takes `where`, `query` and `children` included, so the flag reaches them all;
  - a workspace setting turns the flag on by default, for scripts that depend on the old output.
- **`stdlib/query` loses `all`.** It lifted `query`'s hiding of closed issues; with nothing hidden there is nothing to lift. bd still accepts `--all` and the `--include-*` flags (`--include-templates`, `--include-gates`, `--include-infra`) on the list commands that had them. They are client switches, not parameters: each turns the default filter, or the part of it that it names, back off. With the filter off by default they change nothing, so old scripts keep working.
- **`graph`'s `--all` and `--open`** are left to the dependency pass (*Open design work*, item 5).

### One command, one round trip (#742)

Donna, 2026-12-12: the rule binds this design, the Stage 2 work, and not bd's old v0 path, where `getContext` and the read-before-write come from. **Each bd command sends exactly one request to the service.** The one other read is the operation descriptor, and only when bd's cached copy is cold. The design meets the rule this way:

- **No context call.** bd caches the descriptor (*Before the first operation*). Type words, the type registrations (*Type-owned writes*), the default filter and the filter flags all come from that cache, so `bd create bug …` and `--default-filter` cost no request of their own.
- **No read before a write.** A guard travels with the write (`ifRevision`, `precondition`, `issue/update`'s `ifStatus` and `ifAssignee`), and the service refuses a write that fails it. bd never reads to check first.
- **Many ids, one call.** Every command that takes several ids sends them all in one call: `show`, `update`, `delete`, `close`, `reopen`, `defer`, `label add`. The service dispatches per id (*Type-owned writes*); the client never fans out.
- **A read gathers what it prints.** `stdlib/show` with `expand` answers the comments and dependents in the same call, in text mode as in `--json`, and `show --current` is answered by the service.
- **A write answers what bd prints.** `create`, `close`, `priority`, `note` and the other issue writes answer the representation. `UpdateOutcome` now carries the resource after the change, as Core's `patch` answers it, so `bd update --json` needs no second read.
- **Output follows the answer.** Where bd prints more today than the operation answers (the target's title after `label add`, `comment` or `tag`), bd prints what the answer holds rather than reading again. This settles gastownhall/bdp#813's group 3 ("may a command make a second read?") for this design: no.
- **Modes stay one call.** `bd ready --claim` calls `issue/claim-next` instead of `issue/ready`, not as well as.

**The one exception, open:** `bd edit` is interactive. It reads the value, opens the editor, and writes the result: a read before the human and a write after, guarded by `ifRevision`. `issue/edit` as declared can't carry the edited value (the council, 2026-12-12), so `bd edit` becomes a client workflow over `stdlib/show` and `issue/update`, at two requests. Still open item 8.

### Facade names (#739)

Donna, 2026-12-12: this design settles the names of the generic family, by bdp-cli §6.2's rule (the path's last segment is the name, and the package prefix qualifies): **`stdlib/show`, `stdlib/create`, `stdlib/update` and `stdlib/delete`**, each taking one ref or many. When this design lands, the rest follows:
- stdlib's `showMany` and `deleteMany` take these paths;
- bdp-cli's `getMany` and `deleteResource` (A-002, B.2–B.4) follow;
- issue.lumen's promised `updateResource` and `createResource` follow;
- the Core prose at L375–377 follows;
- the catalogs regenerate.

bd looks an operation up by package and name, never by bare name, because `create` and `update` exist in both `stdlib` and `issue`. That change is in donnabox/beads, into `stage2/bd-connect`.

### How a service answers stdlib (interim, for bd serve and bdp serve)

Donna, 2026-12-12: bd serve and bdp serve both host this design for the outcome playtests, so they must answer the same where the signatures leave room. These answers hold until a ruling replaces one. Shelly found them building bdp-rs's stdlib (2026-12-13).

- **Paging is Core's.** A list answers a `ResourcePage`. Its `cursor` resumes the sequence with Core's `pull` (as its `after`), and a first answer carries the `channel` that holds the whole sequence. No stdlib list takes an `after` of its own. A service that assembles a list from one `enumerate` passes that read's cursor and channel through. `count` answers one number and doesn't page.
- **`select` is applied by the service.** A stdlib answer may be assembled from several primitive reads, so the service applies Core's `selector` to each item itself, with Core's semantics. It MAY pass the selector down to a primitive read where the scope offers one. Refusing `select` is not conformant.
- **`delete.dryRun` is false on the wire,** as on Core's `delete`. bd's preview-by-default is the CLI default (`extern.cli.default: true`), not a wire default.
- **`delete.cascade` is accepted, and changes nothing yet.** No generic relationship makes one resource block another's delete until the dependency pass, so `retired` is just the target. `rev` is the tombstone's revision when the scope reports one, and absent otherwise.
- **A `via` condition in a `where` is refused,** with `invalid-parameter`, until the dependency pass settles edges.
- **`stdlib/create` refuses a `requestedId` under `sys/` or `bdp/`,** as Core's `create` does.
- **A proxy forwards only the operations its scope declares.** An upstream's answer names channels in the upstream's scope, which the proxy can't pull and whose ids can collide with its own. So a proxy whose scope doesn't declare an operation composes it over the upstream's primitives, and the channels are its own. A proxy that does forward must rewrite channel ids to absolute ones.
- **Cost depends on pushdown.** Lists show everything, so a filtered list over a scope that can't evaluate the whole `where` scans every resource and holds the matches in an opened channel. Pushing `where` down to the scope is what keeps that bounded. A service that can't push it down is conformant, but slow on large scopes.

### Still open

1. **The override flag.** Its name, and whether one filter per type is enough: today `list` and `query` hide different things, so one filter makes `bd query --default-filter` also hide templates and gates. Also the name of the setting that turns it on.
2. **Generic `update` vs Core `patch`.** `stdlib/update` takes `set` and `unset` rather than Core's JSON Patch. That reads well at the CLI and in a registered operation's parameters, but it can't express an array edit. Decide whether it also takes `patch`.
3. **Issue's delete.** bd's delete rewrites text references to a deleted issue (`[deleted:<id>]`) in other issues. Either `issue/Issue` registers an `issue/delete` that keeps the rewrite, or the rewrite goes.
4. **`createGraph`** becomes the registered create of a plan type once Rachel's batch design lands; it stays as `stdlib/createGraph` until then.
5. **The CLI hint for type dispatch** (call it G5). Its spelling, to add to bdp-cli §6.1 and the members generator together. The playtest `bd` and the corpus on donnabox/beads#392 learn it at the same time; until then their `create` and `update` cases still describe the pre-12-12 signatures.
6. **Creating several issues from a file.** `issue/create`'s `file` (one issue per `##` heading) answers one `rep`, and a remote service can't read a client's file. It wants a bulk form that takes the parsed records and answers every result; that waits on Rachel's batch design, like `createGraph`.
7. **Moves out of `stdlib`** the council found (2026-12-12): `show.current`, `graph`'s lifecycle flags, `link`'s `DependencyType`, `dep/relate`, `children`'s parent-child relation, `lint` and `types.sections`, export's and import's bd policies, and `search`'s sort names. Each is issue meaning in a generic operation. They go with the dependency pass, which settles which relationships are generic.
8. **`bd edit` and the round-trip rule.** Two requests around the editor (*One command, one round trip*). Either that is accepted as the interactive exception, or `edit` goes.
9. **Where type registrations live on the wire.** Today they're type metadata (`bdp.create`, `bdp.update`), which `reflect` would carry once the catalog exports type metadata (Rachel has that generator change). The alternative is a computed field on Core's `BeadType`, which is a Core change through Lydia. bdp-rs reads the metadata in the meantime.
10. **The query language's contract.** `stdlib/query` takes `q` as text the service parses, with no grammar specified. Donna's original design was a DU that takes text or an AST. The same question about the old AST format comes up for batch. Deferred to a CATR (Donna, 2026-12-12).
11. **Registered creates for `Gate` and `Event`.** `issue/gate/create` has its own command and parameters, and `bd create --type event` takes event-only flags. Either each type registers its own create (`bd create gate …`), or they stay as they are, beside `issue/create`.
12. **`limit: 0`.** In Core and stdlib it means "no items; open the channel". bd uses it for "no limit" on `ready`, `history`, `events tail`, `export`, `dep cycles` and `purge`. Deferred to a CATR (Donna, 2026-12-12).

## How to read a section

- **Calls today:** the asbuilt operations the command calls, in order, one line per distinct sequence, with how many runs took it.
- **Pattern:** why a compound command makes more than one call.
  - **A**: it looks each issue up (`getIssue`) and then acts. Ruled (2026-12-11): a package operation takes the id as given and resolves it on the server, so the lookup goes away.
  - **B**: it reads settings (`getSetting`, `listSettings`) and then acts. Ruled (2026-12-11): the server applies its own config, so the read goes away.
  - **A+B**: both, then one action.
  - **fan-out**: it repeats one read per item, which a many-item operation replaces.
  - **workflow**: a real multi-step workflow. It needs its own designed operation.
- **Successor:** the package operation the plan's ledger names for the asbuilt call that does the work. "none yet" means no package operation is declared for it.

## The command map

One row per asdesired operation: the bd command it serves, the asbuilt operations that command calls today, its asdesired name, and the package operation it replaces. Generated by `scripts/stage2-audit/command_map.py` from this file's own operations and measured sections, so edit the operations, not the table.

- **asbuilt name(s):** what the replay saw the command call. In a command that makes several calls, the lookups rules A and B remove (`getIssue`, `getSetting`, `listSettings`) are left out. "—" means the replay saw no asbuilt call: the command works locally today or refused over BDP. A few operations also list the asbuilt operations they take over that no command called (`stdlib/createGraph` lists `applyBatch` and `batchCreateIssues`, which `bd create --graph` calls, not `bd batch`).
- **today's package name:** matched by CLI path, plus a few renames. "—" means no package operation exists yet.

<!-- generated by scripts/stage2-audit/command_map.py: begin -->

| CLI name | asbuilt name(s) | asdesired path | today's package name |
|---|---|---|---|
| `batch` | — | `stdlib/batch` | `stdlib/batch` |
| `children` | `listIssues` | `stdlib/children` | — |
| `comment` (`comments add`) | `addComment` | `stdlib/comment` | `issue/comment` |
| `comments` | `getIssue` | `stdlib/comments` | — |
| `count` | `countIssues` | `stdlib/count` | `stdlib/count` |
| `create --graph` | `applyBatch`, `batchCreateIssues` | `stdlib/createGraph` | — |
| `create <type>` (`new`) | — | `stdlib/create` | — |
| `delete` | `deleteIssues` | `stdlib/delete` | `stdlib/deleteMany` |
| `dep relate` | — | `stdlib/dep/relate` | — |
| `dep unrelate` | — | `stdlib/dep/unrelate` | — |
| `events export` | — | `stdlib/events/export` | — |
| `events tail` | `listEvents`, `watchEvents` | `stdlib/events/tail` | — |
| `export` | `listIssues`, `listDependencies`, `listMemories` | `stdlib/export` | — |
| `graph` | `listDependencies` | `stdlib/graph` | `stdlib/graph` |
| `history` | `getIssue` | `stdlib/history` | — |
| `import` | — | `stdlib/import` | — |
| `kv clear` | — | `stdlib/kv/clear` | — |
| `kv get` | — | `stdlib/kv/get` | — |
| `kv list` | — | `stdlib/kv/list` | — |
| `kv set` | — | `stdlib/kv/set` | — |
| `label add` | `updateIssue` | `stdlib/label/add` | — |
| `label list-all` | — | `stdlib/label/listAll` | — |
| `label list` | `getIssue` | `stdlib/label/list` | — |
| `label remove` | `updateIssue` | `stdlib/label/remove` | — |
| `link` | — | `stdlib/link` | — |
| `lint` | — | `stdlib/lint` | `stdlib/lint` |
| `list` | `listIssues`, `listDependencies` | `stdlib/list` | — |
| `query` | `queryIssues` | `stdlib/query` | `stdlib/query` |
| `search` | `listIssues` | `stdlib/search` | `stdlib/search` |
| `show` (`view`) | `getIssue`, `queryIssues` | `stdlib/show` | `stdlib/showMany` |
| `stale` | — | `stdlib/stale` | `stdlib/stale` |
| `tag` | — | `stdlib/tag` | — |
| `types` | `listSettings` | `stdlib/types` | — |
| `update` (generic flags only) | — | `stdlib/update` | — |
| `versions` | — | `stdlib/versions` | — |
| (hidden) | — | `stdlib/relationships` | — |
| (hidden) | `compareAndSetMetadata` | `stdlib/metadata/compareAndSet` | `issue/metadata/compare-and-set` |
| `assign` | `updateIssue` | `issue/assign` | — |
| `blocked` | `listBlockedIssues`, `listBlockingAnnotations` | `issue/blocked` | `issue/blocked`, `issue/blocking-annotations` |
| `close` (`done`) | `batchCloseIssues`, `closeIssue` | `issue/close` | `issue/close` |
| `create` (default type; `create <issue type>`) | `createIssue` | `issue/create` | — |
| `defer` | `getIssue` | `issue/defer` | `issue/defer` |
| `dep add` | `addDependencies`, `listDependencyCycles` | `issue/dep/add` | `issue/dep/add` |
| `dep cycles` | `listDependencyCycles` | `issue/dep/cycles` | `issue/dep/cycles` |
| `dep list` | `listRelatedIssues`, `listDependencies` | `issue/dep/list` | `issue/dep/list` |
| `dep remove` (`dep rm`) | `listDependencies`, `removeDependency` | `issue/dep/remove` | `issue/dep/remove` |
| `dep tree` | `getDependencyTree` | `issue/dep/tree` | `issue/dep/tree` |
| `duplicates` | — | `issue/duplicates` | `stdlib/duplicates` |
| `edit` | — | `issue/edit` | — |
| `epic status` | — | `issue/epic/status` | — |
| `find-duplicates` (`find-dups`) | — | `issue/findDuplicates` | `stdlib/similar` |
| `gate add-waiter` | `updateIssue` | `issue/gate/addWaiter` | — |
| `gate check` | `queryIssues`, `closeIssue` | `issue/gate/check` | — |
| `gate create` | `createIssue` | `issue/gate/create` | — |
| `gate list` | `queryIssues` | `issue/gate/list` | — |
| `heartbeat` (`hb`) | `heartbeatIssue` | `issue/heartbeat` | `issue/heartbeat` |
| `mol burn` | `listDependencies`, `deleteIssues` | `issue/mol/burn` | — |
| `mol current` | `listIssues`, `listDependencies`, `batchGetIssues`, `listRelatedIssues` | `issue/mol/current` | — |
| `mol distill` | `listDependencies` | `issue/mol/distill` | — |
| `mol progress` | `batchGetIssues`, `listRelatedIssues` | `issue/mol/progress` | — |
| `mol squash` | `listDependencies`, `deleteIssues`, `createIssue`, `closeIssue`, `updateIssue` | `issue/mol/squash` | — |
| `note` | — | `issue/note` | — |
| `orphans` | — | `issue/orphans` | — |
| `priority` | — | `issue/priority` | — |
| `promote` | `updateIssue`, `addComment` | `issue/promote` | — |
| `purge` | `sweepIssues` | `issue/purge` | `issue/sweepIssues` |
| `q` | — | `issue/q` | — |
| `ready` | `listReadyWork`, `batchGetIssues`, `listRelatedIssues`, `listDependencies`, `claimNextIssue` | `issue/ready` | `issue/ready`, `issue/claim-next` |
| `reclaim` | `reclaimIssues` | `issue/reclaim` | `issue/reclaim` |
| `recompute-blocked` | — | `issue/recomputeBlocked` | `ops/recompute` |
| `reopen` | `reopenIssue` | `issue/reopen` | `issue/reopen` |
| `set-state` | `createIssue`, `updateIssue` | `issue/setState` | — |
| `state` | `getIssue` | `issue/state` | — |
| `status` (`stats`) | `getStats` | `issue/status` | `issue/stats` |
| `unclaim` | `releaseIssue` | `issue/unclaim` | `issue/unclaim` |
| `undefer` | `getIssue` | `issue/undefer` | — |
| `update` (default type's flags) | `updateIssue` | `issue/update` | — |
| (hidden) | `countReadyWork` | `issue/readyCount` | `issue/ready-count` |
| (hidden) | `countDependencyEdges` | `issue/dep/count` | `issue/dep/count` |
| (hidden) | `advanceMolecule` | `issue/mol/advance` | `issue/advance` |
| `forget` | `forgetMemory` | `memory/forget` | `memory/forget` |
| `memories` | `listMemories` | `memory/memories` | `memory/memories` |
| `prime` | `listMemories` | `memory/prime` | — |
| `recall` | `getMemory` | `memory/recall` | `memory/recall` |
| `remember` | `rememberMemory` | `memory/remember` | `memory/remember` |
| `config get` | `getSetting` | `ops/config/get` | `ops/config/get` |
| `config list` | `listSettings` | `ops/config/list` | `ops/config/list` |
| `config set` | `setSetting` | `ops/config/set` | `ops/config/set` |
| `config unset` | `unsetSetting` | `ops/config/unset` | `ops/config/unset` |
| `ping` | `health` | `ops/ping` | `ops/health` |

<!-- command map: end -->

### Scrub, 2026-12-11

> **Open** — Brianna, for Donna. Done in this pass:
> - **Added 13 operations** for commands bd already routes over BDP that the map lacked: `tag`, `label list-all`, `edit`, `versions`, `events export`, `kv get`/`set`/`clear`/`list` (stdlib), and `priority`, `q`, `note` (issue). Plus `createGraph` for `bd create --graph`, which the batch design owns.
> - **Fixed `create` and `batch`.** `applyBatch` is `bd create --graph`'s call, so it moved to the `createGraph` row. `bd batch` calls no asbuilt operation; it sends `stdlib/batch`.
> - **Sorted** each package's rows by command.
>
> Still open:
> 1. **One naming rule.** *Settled* by Donna's naming rule (2026-12-11): the path's last segment is the operation's name, and the signatures below follow it (`stdlib/show`, `issue/close`). What this item first said: paths and names disagree: `stdlib/showResources` matches its operation, but `issue/close` names `closeIssues` and `stdlib/relate` names `relateResources`. Proposal: the path's last segment IS the operation name (`issue/closeIssues`), so the map needs one column fewer and nothing drifts.
> 2. **Generic or issue, three rows.** *Settled*: the map and signatures do what this proposed (`stdlib/children`, `stdlib/orphans`, `ops/recomputeBlocked`, `issue/purge`). `children` and `orphans` read parent-child, which is a relationship, so they move to `stdlib` with the relationships tranche. `recompute-blocked` and `purge` are maintenance; today's package puts `recompute` in `ops`. Proposal: `recompute-blocked` moves to `ops`, and `purge` (closed issues past retention) stays in `issue`. *Since then (2026-12-12): `recomputeBlocked` and `orphans` are in `issue`. `orphans` reads commit references to open issues, not parent-child.*
> 3. **Rows the replay cut short.** `defer`, `undefer` and `unclaim` show only the `getIssue` lookup: their write never ran in the replay. `comments`, `label list`, `history` and `state` show `getIssue` because over v0 that read is the whole command.
> 4. **`tag` vs `label add`.** Two commands, one write (`bd tag` is `label add` for one label, printed differently). Under "every command has an operation" both stay; they are the first pair aliasing would merge.
> 5. **`versions` vs `history`.** Both read a resource's revisions; they differ in printing. Same as 4.

## The three issue reads: `getIssue`, `queryIssues`, `listIssues`

> **Open** — For discussion with Donna, 2026-12-11. Measured from the replay (run2) and read from asbuilt and bd's source.

### What each one is

| | `getIssue` | `queryIssues` | `listIssues` |
|---|---|---|---|
| **asks for** | one issue, by its exact id | issues matching a `bd query` expression | issues matching flat filters |
| **takes** | `id`, plus `include_comments`, `include_dependents`, `brief_deps` | `q` (the expression text), `all`, `sort`, `reverse`, `limit` | 50 filter parameters, `sort` (`created` or `priority` only), `cursor`, `limit`, `brief` |
| **answers** | `IssueDetails`: the issue with labels, dependencies, counts and its `revision` (the token a guarded write needs); comments and dependents only when asked | `QueryPage`: rows, no cursor | `IssuesPage`: rows with counts, and a cursor |
| **what it can say that the others can't** | the full detail of one issue, and its revision | a disjunction (`type=bug OR label=urgent`) | the default exclusions `bd list` applies (closed, templates, gates, infra types) and keyset paging |

### Which commands call each, and why

- **`getIssue`: 35 commands.** In almost all of them it is a lookup before the real call: bd reads the issue to resolve its id or check it, then writes (`update`, `close`, `dep add`, and others). Rule A (2026-12-11) removes those lookups: a package operation takes the id as given. Where it IS the work, the command is a read of one issue: `show`, `history`, `label list`, `state`, `comments`. `defer`, `undefer` and `unclaim` make only the `getIssue` call in the replay; their write never happened there.
- **`queryIssues`: 4 commands.** `bd query`, which is the language itself; `bd gate list` and `bd gate check`, which find gates with an expression; and `bd show --current` (below).
- **`listIssues`: 5 commands.** `bd list`; `bd search` (its text goes in `q`); `bd children` (`parent=`); `bd export` (`--all`, paging through everything); `bd mol current`.

### Why `bd show` sometimes calls `queryIssues`

Only with `--current`, which shows "the issue I'm working on". bd works out which one that is before it shows anything (`issueops.FindCurrentIssue`):
1. it asks `status=in_progress AND assignee=<me>`, limit 1, through `queryIssues`;
2. if nothing comes back, it asks again with `status=hooked`;
3. if still nothing, it falls back to the last issue this workspace touched, a local file;
4. then it reads that issue with `getIssue`.

"Me" is the actor bd works out locally (git user or `--actor`). So `--current` is really a second question, "which issue is current for this actor", asked before the show. Three ways it could go:
- **(a) An issue operation answers it:** `issue/current(actor)` returns the current issue, or nothing. `bd show --current` becomes a mode of `show` that calls it. It is issue meaning (in progress, hooked, assignee), so it belongs in `issue`. The last-touched fallback stays in bd, and costs a second call only when the first finds nothing.
- **(b) `showResources` takes a `where` instead of ids,** limit 1. That makes `show` a query, which blurs the two.
- **(c) Leave it as two calls.** It breaks one command, one round trip.

Brianna leans to (a).

Two smaller findings from the same trace:
- **Text-mode `bd show` makes three reads where `--json` makes one.** Text mode reads the issue, then its dependents, then its comments, each as a separate `getIssue`. JSON mode asks for all three in one `getIssue` with the include flags. With `stdlib/show`, both modes send one request, and dependents and comments are an `expand` (G3).
- **`bd show a b c` makes one read per id.** `stdlib/show` takes all the ids at once.

### What this means for the design

- **`getIssue` → `stdlib/show`.** Ids from the positionals; `include_comments` and `include_dependents` become `expand`; `brief_deps` becomes a selector flag (G3: the client sends the whole selector; no named selector on the server). The revision comes with every Core resource, so the guarded-write token survives.
- **`queryIssues` and `listIssues` ask the same question in two spellings.** Both are "a predicate, an order, a page". In BDP both send one `where`: bd parses the query language into it, or builds it from list's filter flags (G2). They differ only in defaults: `list` hides closed issues, templates, gates and infra types, and pages with a cursor; `query` hides closed issues unless `all` is set or the expression tests status or close time. **Asked of Donna, and ruled below (two operations, `stdlib/query` and `stdlib/list`):** are `queryResources` and `listResources` one operation, with `bd query` and `bd list` differing only in how bd builds `where`? `listResources` is one of the five fine-tuned designs, so this is asked, not assumed.
- **`bd search`, `bd children` and `bd export` are `listIssues` calls in costume:** a text match, a parent filter, and "everything, paged". They stay as named operations while we bootstrap (*Recorded decisions*), and each lowers to the same read underneath.

### Design jam: one read for `list` and `query`

> **Ruled** — Donna, 2026-12-11. Two operations, `listResources` and `queryResources`: every top-level command needs an operation with a high-fidelity parameter and output projection, so their signatures differ as their commands do (until there is aliasing). A generalizing `eval` over list, query and count was sketched and dropped: "way too hard and YAGNI". The four commands get an automated 1:1 projection instead (*Full drafts*).

## Input for the batch design (for Donna and Rachel)

> **Open** — Gathered by Brianna, 2026-12-11, for the wrapper-bodies-lower-to-batch design. Measured facts only; no design here. Each item says where it was read.

### 1. The wrapper corpus: bd already sends most one-liners as one or two calls

bd's BDP routes (`cmd/bd/bdp_generic_*.go` on gastownhall/beads#8765) already express about 25 commands as one primitive or stdlib call. Each is a candidate body, written as calls:

| command | what bd sends over BDP today |
|---|---|
| `bd priority ID N` | one `patch` of `priority` (= `bd update ID --priority N`) |
| `bd q TITLE` | one `create` (= `bd create`), printing only the id |
| `bd tag ID LABEL`, `bd label add` | one `put` of the `stdlib/Label` whose id is made from its key |
| `bd label remove` | one `delete` of that Label |
| `bd label list ID` | one list of the Labels on ID |
| `bd comment`, `bd comments add` | one `create` of a `stdlib/Comment` pointing at the issue; the author comes from the request |
| `bd comments ID` | one list of the Comments on ID, by birth time then id |
| `bd kv set` / `get` / `clear` / `list` | `stdlib/kv/*`, or a `put` / `get` / `put` of the empty value / a list |
| `bd remember` / `recall` / `forget` / `memories` | `memory/*`, or a `put` / `get` / guarded `delete` / a list |
| `bd edit ID` | a `get`, then a `patch` guarded on the revision read (read-modify-write) |
| `bd versions ID`, `bd history ID` | `revisions`, read to the end |
| `bd count`, `bd search`, `bd stale`, `bd status` | one `stdlib/count` or `stdlib/query` with a built predicate |
| `bd note` | REFUSED: appending to a text member is a read then a write, or an operation that appends, and none is declared |

Two shapes recur: **one call with arguments built from the flags** (most), and **read, then a write guarded on what was read** (`edit`, and `note` if it is built).

### 2. The asbuilt wrappers that still compose several v0 calls

From the replay (*The command map*), after rules A and B remove the id lookups:
- `assign`, `label add`/`remove`, `gate add-waiter`: one `updateIssue`.
- `set-state`: `createIssue` then `updateIssue`.
- `promote`: `updateIssue` then `addComment`.
- `gate check`: `queryIssues` then `closeIssue` per gate due: a read whose result feeds the writes.
- `mol squash`: `listDependencies`, `deleteIssues`, `createIssue`, `closeIssue`, `updateIssue`: the longest workflow.

`gate check` and `mol squash` need a later call to use an earlier call's result.

### 3. What batch carries today: `stdlib/batch`

`batch(items: [BatchItem], atomic: bool = false) -> [BatchResult]` (stdlib.lumen.md §2.4):
- an item is `{id, op, arguments}`: `op` is a primitive name or an operation path; the target is an ordinary argument;
- each result is `{id, outcome}`; `atomic: true` is all or nothing, with the rolled-back siblings reported `canceled`;
- items apply in array order; one scope per batch; a nested batch faults.

**What it lacks, measured against its users:** a later item cannot refer to what an earlier item produced. It has no binding from an item's result to a later item's argument.

### 4. What `applyBatch` adds, and which parts its one caller uses

Its only caller is `bd create --graph` (gc's molecule pour and dispatch). See *5. `bd batch`'s own grammar*, below. The load-bearing parts:
- **Keys:** a `create` item may carry a plan-local `key`. Later items address that row by key; an existing row by id. A key reaches BACKWARD only, except a create's `metadata_refs`, which may reach forward or to itself.
- **Key → id map in the answer:** the one fact the request cannot carry, and the only part of the answer gc reads.
- **All or nothing,** with an END GATE: after every item lands, every scheduling edge the request added is re-checked against the parent-child closure the whole request produced.
- **Ordered, never reordered:** "clear the old blockers, then set the new" is a sequence.
- **Item kinds used:** `create`, `dep_add`, and `update` for the assignee only (`assign_after_create`: assigned last, so the assignment lands once the graph exists). `close` is never used.
- **Limits:** 1000 items; a large request gets a longer deadline.
- **One failure names the item:** there are no per-item outcomes; the problem carries the failing item.

### 5. `bd batch`'s own grammar

A line script parsed by bd: `close <id> [reason]`, `update <id> k=v...` (status, priority, title, assignee, force), `create <type> <priority> <title>`, `dep add <from> <to> [type]`, `dep remove <from> <to>`. Over BDP today bd sends the `create` and `update` (status, priority, title) lines as one atomic `stdlib/batch`, and refuses the batch for `close`, `dep add`, `dep remove` and assignee, which are issue behavior.

### 6. Questions the measurements raise

- **References between items.** `stdlib/batch` has none; `applyBatch`'s keys are its most-used feature. If a body's calls lower to batch, a body that uses one call's result in the next needs this.
- **Outcomes.** `stdlib/batch` reports one outcome per item; `applyBatch` reports one failure for the whole request. A wrapper body presumably answers one value: which item's?
- **Guards.** `bd edit`'s read-modify-write needs a write guarded on a revision read in the same body.
- **Issue behavior inside a body.** `close`, dependencies and assignment are issue operations, so a body calls `issue/*` operations, not only primitives. `BatchItem.op` already allows an operation path.

## Recorded decisions (Donna, 2026-12-11)

- **Relationships are a design tranche, not a mechanical translation.** The `dep *` commands need a generic counterpart for relationships between any resources. Bootstrap with BOTH in place: the dependency operations (in `issue`) and the relationship operations (in `stdlib`). The dependency-specific ones keep a few oddities of their own. This is real design work, owned by Brianna with the issue and dependency type hierarchy.
- **Batch design: Donna and Rachel hold the pen.** A wrapper's body, written with Lumen's call syntax, lowers to the mini-AST batch takes, so the one-line wrappers over a read or an update and batch are one design. Brianna and Donna work the breadth of this file.
- **The convenience wrappers stay as top-level operations while we bootstrap.** `state`, `label list`, `comments`, `history`, `children` and the like are thin wrappers over a read, and we may not need them in the end. We keep them because the `bdp` reference client builds nearly all of its command tree by reflection against a service: a command appears only if an operation stands behind it. Donna and Rachel are looking for a better way to make a command appear.

- **`stdlib` works for every bead and relationship type (Donna, 2026-12-12).** "stdlib/* need to work for ALL bead/relationship types. Period." This is the design exercise's job. Today `stdlib/create`, `stdlib/update` and `stdlib/link` take issue types, and every `where` takes its filters `from: "issue/Issue"`: each is a place this file still has to make generic.

## Generic or issue-specific: the categorization

> **Open** — First cut by Brianna, 2026-12-11; three calls ruled below. Donna's rule: the v0 surface was bulk-imported as `*Issue*` operations, but many are generic. A generic operation becomes a standard-library operation named `<verb>Resources` (`countIssues` → `countResources`, `queryIssues` → `queryResources`). An operation that is really about issues stays in `issue` (`issueReady`).

**Generic: replaced by a standard-library operation (or a Core primitive).** Each of these works on any resource; nothing in it needs issue semantics.

The *becomes* column gives the operation's path under the naming rule (the path's last segment is the name). This cut first named them `<verb>Resources`.

| asbuilt | becomes | today's stdlib name |
|---|---|---|
| `queryIssues` | `stdlib/query` | `query` |
| `countIssues` | `stdlib/count` | `count` |
| `listIssues` | `stdlib/list` | (none yet) |
| `batchGetIssues` | `stdlib/show` | `showMany` |
| `deleteIssues` | `stdlib/delete` | `deleteMany` |
| `listRelatedIssues` | `stdlib/graph` | `graph` |
| `applyBatch`, `batchCreateIssues` | `stdlib/batch` (and `stdlib/createGraph` for `bd create --graph`) | `batch` |
| `compareAndSetMetadata` | `stdlib/metadata/compareAndSet`: metadata is on every resource | (filed under `issue` today) |
| `createIssue`, `getIssue`, `updateIssue` | `stdlib/create`, `stdlib/show`, `stdlib/update` (Core `create`, `show`, `patch` as the fallback) | — |
| `listEvents`, `watchEvents` | `stdlib/events/tail` (Core `pull` on the changefeed beneath it) | — |
| `getContext` | gone: the operation-signature read replaces it | — |

**Issue-specific: stays in `issue`.** Each needs what an issue means: status and close, readiness, claims, blocking dependencies, molecules.

`listReadyWork` (`issueReady`), `countReadyWork`, `listBlockedIssues`, `claimIssue`, `releaseIssue`, `heartbeatIssue`, `claimNextIssue`, `reclaimIssues`, `closeIssue`, `reopenIssue`, `batchCloseIssues` (a batch of `close`), `advanceMolecule`, `getStats` (counts by issue status), `sweepIssues`, `listBlockingAnnotations`, and the dependency family: `addDependencies`, `removeDependency`, `listDependencies`, `countDependencyEdges`, `getDependencyTree`, `listDependencyCycles`.

**Other packages:** `memory` (`rememberMemory`, `forgetMemory`, `listMemories`, `getMemory`) and `ops` (`health`, `listSettings`, `getSetting`, `setSetting`, `unsetSetting`).

**Ruled (Donna, 2026-12-11):**
- **`addComment` targets a resource, not an issue.** In `bd serve`'s CI there are only issues, so it just works there. On arbitrary beads, the general implementation needs Comment/Annotation types; that is a second pass, on Shelly's side.
- **Dependencies: the dependency operations only, for now.** The issue and dependency types are Brianna's, copied here from `issue.lumen.md` and malleable.
- **Names: this file gives everything its new definition**, standard library included, starting from what `stdlib` and the other packages have.

## Before the first operation: the operation-signature read

Ruled 2026-12-11:

- **The read is Core `show`.** `GET /sys/packages/<binding>/<name>` returns the `Operation` resource: its signature, its effect markers and its bead metadata. Core already says an Operation is a resource that `show` reads. There is no new operation and no Core change. `bd serve` gains the route, which serves the descriptor that `stdlib/reflect` already builds.
- **bd caches the descriptor.** It reads the descriptor again only when its copy is cold or the service says the operation changed, so a command stays one round trip. The server still validates every call, so a stale copy can only produce a worse error message, never wrong behavior.
- **Over BDP, bd stops calling `getContext`.** Capabilities come from discovery, and the project pin comes from `/sys/capabilities` metadata (gastownhall/bdp#689). `getContext` stays in asbuilt for v0.
- **Help text and CLI hints live where Core declares them** (gastownhall/bdp#873, ruled 2026-12-11; this replaces the D3.a bootstrap):
  - every operation, type, channel, parameter and record property has a declared `about`. There is no copy in `metadata.about`;
  - each parameter has its own `metadata` bag, which carries tool hints only: `metadata.extern.cli` = `{ "positional", "flag", "short", "default", "hidden", "source" }`. `default` keeps the parameter's own JSON type;
  - a record property has the same `about` and `metadata` bag, which carries G2's `filters`;
  - the return clause has `Signature.returns` = `{ about?, metadata? }`;
  - the operation-level `extern.cli` keeps `mount`, `name`, `aliases`, `hidden` and G1's `modeOf`; the type-level one carries G3's `selectors`;
  - a server serves `about` and the bags verbatim and never interprets `extern`;
  - CLI short help is the first sentence of `about`, derived by the client. The catalog's `summary` is dropped.

## CLI attributes the projection lacks: G1–G4 (ruled)

Drafted by Brianna, reviewed by Rachel. **Ruled by Donna on 2026-12-11:**
- G1 (a) now, for speed. The target folds the mode into the operation.
- G2 approved as drafted.
- G3 split: a flag that changes the data is a select or expand the service handles; a flag that only changes printing stays in the client.
- G4 approved as drafted.

The projection check (`scripts/stage2-audit/projection_check.py` on donnabox/beads#392) compares each package operation's projected command with bd's pinned command tree. On 2026-12-11, against main `a0f58f6c` (a dated snapshot; the current report is under *How this file is checked*):
- 64 operations carry a CLI name, and 1 projects exactly.
- 22 belong to command groups the packages declare and bd doesn't have yet (`bd memory …`, `bd ops …`). These are new surface, not errors.
- 9 name a command bd doesn't have. Most are reached in bd through a flag on another command (G1).
- 112 distinct product flags have no projected source.

Most of the 112 fall into four shapes the current hints can't say. The rest are plain parameters missing from the package text, which is a data fix, not a design question.

All four use the layout above (#873), and every hint lives under `extern.cli`. Each hint is said ONCE: on the operation, on one parameter, or on a type that many operations share.

### G1: mode flags (a flag that calls a different operation)

`bd ready --claim` claims the next ready issue: one command, two operations, and the flag picks which. (`bd update --claim` was a mode too, calling `issue/claim`; on 2026-12-12 it folded into `issue/update` as a parameter, as the ruling below has every mode do in its turn.)

**Strawman:** the second operation binds itself to the first OPERATION as a mode, in its operation-level `extern.cli`:

```yaml
# on issue/claim-next
extern:
  cli:
    modeOf: { of: "issue/ready", flag: "claim" }
```

- The projection adds `--claim` to `issue/ready`'s command. With it set, the command calls `issue/claim-next` instead.
- `of` names the operation, not the CLI name, so renaming a command can't silently orphan a mode.
- Flags whose names match a parameter on both operations are shared. Any others belong only to the mode.
- **Ruled (Donna, 2026-12-11):** `modeOf` is right for now, because it gets bd moving fastest. The target is different: `issue/ready` takes a `claim` parameter itself and does the claim-next work on the server. Then a client that isn't bd (gc, an agent) asks for "the next ready issue, claimed" in one call, and `--claim` projects as an ordinary parameter flag. The same fold applies to the other modes when each one's turn comes.
- `bd create --file` was first drafted as a mode calling `stdlib/batch`. The signatures instead give `issue.create` (then `stdlib.create`) its own `file` parameter, and `bd batch` is a command of its own, which a mode cannot be (*How this file is checked*).
- **Checker rule:** two operations claiming the same mode flag on one operation is an error.

`count --by-status` is NOT a mode: it is `count`'s grouping parameter, which waits on the groupBy ruling.

### G2: filter flags (many flags fold into one `where`)

About 40 flags (`--priority-min`, `--status`, `--created-after`, `--no-assignee`, `--deferred` …) each add one condition to the same `where`, combined by `and`. bd's own routing table already records the condition each one makes (`internal/bdproute/testdata/flag-table.md`): `--priority-min` is `priority>=VALUE`, and `--no-assignee` is `missing assignee`.

**Strawman:** declare the filter flags once, on the TYPE's property, not on each operation. Each one names its arm of Core's condition union and, for `compare`, its operator, using the wire's own names, so lowering is mechanical and checkable against the union:

```yaml
# on BeadType issue/Issue
properties:
  priority:
    extern:
      cli:
        filters:
          - { flag: "priority",     arm: "compare", op: "eq" }
          - { flag: "priority-min", arm: "compare", op: "ge" }
          - { flag: "priority-max", arm: "compare", op: "le" }
  assignee:
    extern:
      cli:
        filters:
          - { flag: "assignee",    arm: "compare", op: "eq", short: "a" }
          - { flag: "no-assignee", arm: "missing" }
```

- A `where` parameter opts in by naming the type: `extern.cli.filters: { from: "issue/Issue" }`. Every operation that does so gets the same flags, so they are said once rather than on each command. Declared since: 22 flags on `issue.Issue`'s properties, reaching the 14 operations whose `where` names it (the projection report under *How this file is checked* lists where bd offers fewer).
- A flag's value fills the condition's value. A flag on an arm that takes no value (`missing`, `has`) is a bool.
- **Checker rule:** a type filter flag with the same name as one of the operation's own parameter flags is an error.

**Open:**
- Some flags are not one condition: `--overdue` compares two fields, and `--label` waits on labels projecting values (a labels design; gastownhall/bdp#820, which raised it, is closed).
- Some flags are not on the type: `--parent` is a computed projection Issue doesn't declare yet.

### G3: presentation flags (two kinds)

**Ruled (Donna, 2026-12-11).** The test is whether the flag changes what comes back from the service.

**It changes the data, so it is a select or expand that the service handles.** The type names a selector, and the flag sends it:
- `--brief` means fewer fields, which is a select. bd trims the answer itself today only because the service takes no selector yet.
- `--include-comments` is an expand.
- `--head` and `--comments-tail` are a limit inside an expand.
- `--watch` keeps reading as things change. Over BDP that is a feed (`pull`), not a format.

**Settled spelling (Brianna and Rachel, 2026-12-11).** The value is core's own `selector` ([[core.lumen#selector]]), verbatim, so nothing new is spelled:

```yaml
# on BeadType issue/Issue
extern:
  cli:
    selectors:
      - { flag: "brief",            selector: { omit: [ "/body/description", "/body/design", "/body/notes" ] } }
      - { flag: "include-comments", selector: { expand: [ "comments" ] } }
```

- The generator checks each entry against core's `selector` and against the type's real properties. An `omit` path naming a property Issue doesn't have fails the build.
- The client sends the whole selector on the wire. There is no named selector on the server and no Core change; the name is only the flag.
- **Checker rule:** a flag that names both a selector and a parameter is an error, the same clash as G2's.

**It only changes printing, so it stays in bd and out of the package entirely:** `--local-time`, `--pretty`, `--tree`, `--flat`, `--no-pager`, `--max-rows`, and `--short` and `--id` (how ids are spelled). Putting them in the package would make every client that isn't bd carry bd's display choices.

They must not vanish from the projection check either. The checker reads a bd-owned list of printing-only flags, excludes them from the gap, and REPORTS their count on every run (for example "17 printing-only, excluded"). A list that hides a gap without counting it is how 112 becomes 0 without anyone noticing.

"Applies to the type" includes its containers: a page or feed of Issue gets Issue's flags. Root flags (`--json`, `--quiet` …) stay bd's own and are not compared.

### G4: input sourcing (a flag fills a parameter from a file or stdin)

`--reason-file` fills `close`'s reason, `--body-file` and `--design-file` fill text fields, and `--stdin` reads a value from standard input.
**Strawman:** one hint on the parameter's bag, `extern.cli.source`:

```yaml
# on issue/close, parameter reason
extern:
  cli:
    flag: "reason"
    short: "r"
    source: { file: "reason-file", stdin: true }
```

- `file` names the flag that reads the parameter from a path. `stdin: true` lets `-` (or `--stdin`, where bd already has it) read it from standard input.
- The server sees only the value.
- **Checker rule:** at most one parameter per operation may read stdin.

## The design: every operation's signature (first draft)

> **Open** — First draft by Brianna, 2026-12-11, at Donna's ask: "a first draft of the entire design … We just need signatures right now." Typed the same day: every parameter and return type is declared (*Types the signatures name*), and the CI build checks it. Generated by `scripts/stage2-audit/draft_signatures.py` (donnabox/beads#392) from bd's pinned command tree, then hand rules applied; the fences have been hand-maintained since Donna's review of 2026-12-12. Operation bodies (the batch design) are out of scope here.

**The naming rules** (ruled by Donna, 2026-12-11):
- **The package prefix qualifies.** An operation is named by its path's last segment: `stdlib/show`, not `showResources`. Names are unique per folder, not per package (`stdlib/kv/set` and `ops/config/set` are both `set`); the path is the unique id.
- **Identifiers are camelCase and lower to the CLI word** by splitting before each capital: `issue/gate/addWaiter` is `bd gate add-waiter`. Acronyms are written as words (`getUrl`), so every identifier round-trips.
- **Every package mounts at the root, so a path IS its bd command.** No operation declares `extern.cli.name`, except the hidden stand-ins for `issue/create` and `issue/update` (*Type-owned writes*); otherwise only aliases and modes name a command.
- **The path comes from Lumen modules** (Donna, 2026-12-11). Each package is a top-level module and each folder a nested one. Every operation has its own heading and its own fence, and its dotted name places it: `operation issue.gate.addWaiter` is `addWaiter` in module `issue.gate` (donnabox/lumen#63: a dotted name is the module blocks it names, and a module may be reopened in any fence). So it is `issue.gate.addWaiter` in Lumen, `issue/gate/addWaiter` on the wire, and `bd gate add-waiter` at the CLI. No operation carries `bdp.path`. Two packages may share a CLI group: `stdlib.dep` (relate, unrelate) and `issue.dep` both mount under `bd dep`.

**How a signature was drafted from bd's command:**
- **Positionals** come from the command's `use` line. A trailing `[id...]` is `refs: [ ref<T> ]`, the last positional taking the rest (`[cli-positional-rest]`, `specs/src/bdp-cli.lumen.md` §6.2). `T` is `Issue` in `issue` (or the subtype the word names: `ref<Gate>`, `ref<Molecule>`, `ref<Epic>`), `any` in `stdlib`.
- **Each remaining flag is a parameter**, named by the rule above, keeping bd's own help line as its about text (cut to one hover line), its short flag and its default.
- **Each parameter has the type of what it means**, not bd's `string`: a time is a `Timestamp`, a span a `Duration`, a priority an `issue.Priority`, a status an `issue.IssueStatus`, an issue id a `ref<Issue>`, a revision a `Rev`, free text a `text`, and a closed set of words an enum (`issue.DependencyType`, `issue.GateType`). The table is the generator's `RETYPE`.
- **One parameter, one meaning.** A flag that reads a parameter from a file is a `source` on that parameter, not a parameter of its own (G4: `close --reason-file` fills `reason`). Such a parameter keeps its own flag only when a `flag` hint says so (`--description` beside `--body-file`). A flag that also names a positional is a `flag` hint on the positional (`create --title`, `dep add --blocked-by`). A second spelling of one value is an `aliases` hint on the parameter (`--body` and `--message` for `--description`; gastownhall/bdp#891).
- **Filter flags fold into one `where: QueryExpr`** on a read over a set (G2: `extern.cli.filters`). **Flags that change what comes back fold into one `select: selector`** (G3).
- **Left out:** printing-only flags (G3), the root's flags, `--cursor` and `--watch` (a `pull`), `--offset` (not portable), `--dry-run` (open: a parameter or a client preview), `--format` and `--deps` (text output, via `textSelector`), and the flags that say where the CLI writes the answer (`export --output`).
- **Every read in `stdlib` takes a `scope`**, as stdlib's own `query` and `count` do.

<!-- Drafted by scripts/stage2-audit/draft_signatures.py (2026-12-11). Hand-maintained since Donna's review of 2026-12-12: edit here, and don't regenerate this section. -->

### `stdlib`

Generic operations: nothing in them needs to know what an issue is.

#### `stdlib/show`

`bd show`. Also `bd view`.

`current` is issue meaning, and it moves out of stdlib (*Still open* item 7). Until then, a scope that hosts the issue package answers it as described below. A scope without the issue package refuses it with `invalid-parameter` ("`current` needs the issue package"). bd's fallback to the last issue the workspace touched is local to bd, so a server never does it.

```lumen!
---: Show resources.
---extern.cli.aliases: [ "/view" ]
readonly operation stdlib.show(
  ---: Where to look.
  scope: Scope,

  ---: The ids, from the positional arguments and each `--id`.
  ---extern.cli.positional: 0
  ---extern.cli.flag: id
  refs?: [ ref<any> ],

  ---: "Show the caller's current issue instead: in progress and assigned to them, else hooked to them."
  current?: bool,

  ---: Read each resource as it was at this revision.
  asOf?: Rev,

  ---: Projects each resource. The selector flags and the text selector send it (G3).
  select?: selector
)
  -> ShowResult
```

##### `ShowResult`

What `stdlib.show` answers: the resources it found and the refs it did not. One missing id does not fail the read.

```lumen!
---: The resources found, in request order, and the refs that did not resolve.
type stdlib.ShowResult = {
  ---: The resolved resources, each tagged with the ref passed.
  found: [ ShowHit ],

  ---: "The refs that did not resolve: absent, or retired."
  missing: [ MissingRef ]
}
```

##### `ShowHit`

```lumen!
---: One resolved resource in a `show` answer.
type stdlib.ShowHit = {
  ---: The ref the caller passed. An alias stays as typed; `resource.id` is the canonical id.
  ref: ref<any>,

  ---: The resource, projected by `select`.
  resource: ProjectedResource
}
```

#### `stdlib/list`

`bd list`.

```lumen!
---: "List resources."
---extern.cli.name: "list"
readonly operation stdlib.list(
  ---: "Where to look."
  scope: Scope,
  ---: "limit"
  limit?: integer,
  ---: "options"
  options?: DesiredListRequest,
  ---: "decorate"
  decorate?: bool,
  ---: "where"
  where?: Filter,
  ---: "hierarchy"
  hierarchy?: bool
)
  -> [ DesiredIssueRow ] | DesiredListPage
```

#### `stdlib/query`

`bd query`.

```lumen!
---: "Query resources using a simple query language."
---extern.cli.name: "query"
readonly operation stdlib.query(
  ---: "Where to look."
  scope: Scope,
  ---: "q"
  ---extern.cli.positional: 0
  q: string,
  ---: "limit"
  limit?: integer,
  ---: "options"
  options?: DesiredQueryRequest
)
  -> [ DesiredIssueRow ] | DesiredListPage
```

#### `stdlib/count`

`bd count`.

```lumen!
---: Count resources matching filters.
readonly operation stdlib.count(
  ---: Where to look.
  scope: Scope,

  ---: Which resources. bd builds it from the filter flags (G2); nothing is hidden by default.
  ---extern.cli.filters: { from: "issue/Issue" }
  where?: QueryExpr,

  ---: Group the count by the value at this field (`--by-*`).
  groupBy?: FieldPath
)
  -> ResourceCount
```

##### `ResourceCount` and `CountGroup`

What `stdlib.count` answers. Without `groupBy` there is only the total. With it, one group per distinct value at that field, and resources with no value there share one group whose `key` is absent. Interim answers, so that bd serve and bdp serve agree until `groupBy` is ruled (#810 gap 1):
- `groupBy` is a Core `FieldPath`, root-addressed like every Core field path (`["body","status"]`).
- The key is the JSON value at the path. An array value is one key, not one group per element.
- Groups come in descending `count`, then by key in JSON order. `total` counts every match, so it equals the sum of the groups.

```lumen!
---: How many resources match, in all and optionally per group.
type stdlib.ResourceCount = {
  ---: How many match.
  total: integer,

  ---: One entry per distinct value of `groupBy`; absent when the count is not grouped.
  groups?: [ CountGroup ]
}
```

```lumen!
---: One group in a grouped count.
type stdlib.CountGroup = {
  ---: The value at the `groupBy` field; absent for the resources that have none.
  key?: any,

  ---: How many resources have it.
  count: integer
}
```

#### `stdlib/create`

`bd create`. Also `bd new`. Core's `create` ([[core.lumen#create]]), with the same parameters, plus the type's own create: where the type registers one, the service runs it (*Type-owned writes*). At the CLI the type is the subcommand, so `bd create task …` reaches `issue/create` and plain `bd create …` reaches the default type's create (*At the CLI: the type is the subcommand*).

```lumen!
---: Create a resource of a type; a type that registers its own create gets that operation's behavior.
---extern.cli.aliases: [ "/new" ]
operation stdlib.create(
  ---: The scope to create the resource in.
  scope: Scope,

  ---: The type to create. At the CLI, the subcommand (`bd create task`), or the scope's default type.
  ---extern.cli.positional: 0
  type: PathString,

  ---: The body that defines `type`; absent, the service resolves it from `type`.
  authority?: Authority,

  ---: The new resource's properties, in the type's shape (a JSON object at the CLI).
  ---extern.cli.flag: properties
  body?: any,

  ---: The id to give the new resource; absent, the service mints one.
  ---extern.cli.flag: id
  requestedId?: RequestedId,

  ---: An open sidecar the protocol does not interpret.
  metadata?: Metadata,

  ---: A replay key; a repeated create with the same key answers the first result.
  idempotencyKey?: IdempotencyKey
)
  -> rep<any>
```

#### `stdlib/update`

`bd update`. Changes one or more resources. Each ref runs its own type's registered update where there is one, and the generic write otherwise (*Type-owned writes*). At the CLI, `bd update` takes the default type's flags and sends `issue/update` when one of them is given (*At the CLI: the type is the subcommand*).

```lumen!
---: Change one or more resources; each ref gets its own type's update.
operation stdlib.update(
  ---: The resources to change, from the positional arguments.
  ---extern.cli.positional: 0
  refs: [ ref<any> ],

  ---: Properties to set, merged into each body (a JSON object at the CLI).
  set?: any,

  ---: Properties to remove, as root-addressed field paths (`["body","due"]`).
  unset?: [ FieldPath ],

  ---: Change only if the current revision is this one. Only with a single ref.
  ifRevision?: Rev,

  ---: Change only a resource that satisfies this filter; otherwise its outcome is `blocked`.
  precondition?: Filter
)
  -> [ UpdateOutcome ]
```

The answer is one `UpdateOutcome` per ref, in the order given. It is best-effort, like `stdlib/delete`: a blocked or failed ref does not stop the others, so read each outcome's `status`. The call faults only for an error in the whole request (malformed input, or more refs than the scope's `maxBatch`). Carried over from gastownhall/bdp#820's `updateResources`.

##### `UpdateOutcome`

What `stdlib.update` answers for each id. An `updated` outcome carries the resource after the change, as Core's `patch` answers it, so a client prints it without a second read (*One command, one round trip*). `not-found` is spelled as in `DeleteOutcome`, and a retired target is `not-found` with `reason: "retired"`. #820 also had `would-update`, for a dry run; it comes back when `--dry-run` is decided.

- `status` — `updated` (the change is applied, or it changed nothing and minted no revision), `not-found` (absent, or retired), `blocked` (a guard refused it: `ifRevision`, `precondition`, or a type's own guard such as `issue/update`'s `--if-status` and `--if-assignee`), or `failed` (the write faulted for this id, and `problem` says how).

```lumen!
---: What happened to one id in a `stdlib.update` call.
type stdlib.UpdateOutcome = {
  ---: The id this outcome is for, as the caller passed it.
  ref: ref<any>,

  ---: What happened to the id.
  status: "updated" | "not-found" | "blocked" | "failed",

  ---: The id's revision after the call, when `updated`.
  rev?: Rev,

  ---: The resource after the change, when `updated`, as Core's `patch` answers it.
  resource?: rep<any>,

  ---: Why, when `blocked` (for example `precondition-failed`) or `not-found` (`retired` for a tombstone).
  reason?: string,

  ---: The fault this id's write raised, when `failed`.
  problem?: Problem
}
```

#### `stdlib/delete`

`bd delete`. Core's `delete` ([[core.lumen#delete]]) over several refs: the same parameters, one `DeleteOutcome` per ref, best-effort. Each ref runs its own type's registered delete where there is one (*Type-owned writes*); none is registered yet. bd sends it for one id as for many. A ref whose delete faults is `failed`, with its `problem`, once `DeleteOutcome` has them (*Changes to existing types*); the call faults only for an error in the whole request. bd previews by default, so its `dryRun` defaults to true. bd's `--force` sends `dryRun: false`; that needs a negated-flag hint, which the CLI vocabulary doesn't have yet (*CLI attributes the projection lacks*).

```lumen!
---: Delete one or more resources.
operation stdlib.delete(
  ---: The resources to retire, from the positional arguments.
  ---extern.cli.positional: 0
  ---extern.cli.source: { file: "from-file" }
  refs: [ unpinned<any> ],

  ---: Delete only if the current revision is this one. Only with a single ref.
  ifRevision?: Rev,

  ---: Delete only a resource that satisfies this filter; otherwise it is `blocked` (`precondition-failed`).
  precondition?: Filter,

  ---: Also retire the dependents that would otherwise block the delete.
  cascade?: bool,

  ---: Compute the outcome without committing anything.
  ---extern.cli.default: true
  dryRun?: bool
)
  -> [ DeleteOutcome ]
```

#### `stdlib/search`

`bd search`.

```lumen!
---: "Search resources by text."
---extern.cli.name: "search"
readonly operation stdlib.search(
  ---: "Where to look."
  scope: Scope,
  ---: "text"
  ---extern.cli.positional: 0
  text: text,
  ---: "limit"
  limit?: integer,
  ---: "options"
  options?: DesiredListRequest
)
  -> [ DesiredIssueRow ] | DesiredListPage
```

#### `stdlib/stale`

`bd stale`.

```lumen!
---: List resources whose latest revision is older than a number of days.
readonly operation stdlib.stale(
  ---: Where to look.
  scope: Scope,

  ---: Which resources. bd builds it from the filter flags (G2); nothing is hidden by default.
  ---extern.cli.filters: { from: "issue/Issue" }
  where?: QueryExpr,

  ---: Match a resource whose latest `provenance.committedAt` is more than this many days (of 24 hours) ago.
  ---extern.cli.short: d
  ---extern.cli.default: 30
  days?: integer,

  ---: The most resources in the reply.
  ---extern.cli.short: n
  ---extern.cli.default: 50
  limit?: integer
)
  -> ResourcePage
```

#### `stdlib/lint`

`bd lint`.

```lumen!
---: Check issues for missing template sections.
readonly operation stdlib.lint(
  ---: Where to look.
  scope: Scope,

  ---: Which resources. bd builds it from the filter flags (G2); nothing is hidden by default.
  ---extern.cli.filters: { from: "issue/Issue" }
  where?: QueryExpr,

  ---: The id.
  ---extern.cli.positional: 0
  refs?: [ ref<any> ]
)
  -> [ LintResult ]
```

#### `stdlib/graph`

`bd graph`. `--dot` and `--html` choose how bd prints the subgraph, so they never reach the wire (G3, printing-only). `--all` and `--open` choose which resources it covers: *Open design work*, item 1.

```lumen!
---: Display issue dependency graph.
readonly operation stdlib.graph(
  ---: Where to look.
  scope: Scope,

  ---: The id.
  ---extern.cli.positional: 0
  ref?: ref<any>,

  ---: Show graph for all open issues.
  all?: bool,

  ---: Show only open issues (filters out closed/deferred), forces compact layer format.
  open?: bool
)
  -> Subgraph
```

#### `stdlib/history`

`bd history`.

```lumen!
---: Show the version history of a resource.
readonly operation stdlib.history(
  ---: Where to look.
  scope: Scope,

  ---: The id.
  ---extern.cli.positional: 0
  ref: ref<any>,

  ---: Show database audit events instead of commit snapshots.
  events?: bool,

  ---: Limit number of history entries (0 = all).
  limit?: integer
)
  -> ResourcePage
```

#### `stdlib/versions`

`bd versions`.

```lumen!
---: List the recorded versions of a bead.
readonly operation stdlib.versions(
  ---: Where to look.
  scope: Scope,

  ---: The id.
  ---extern.cli.positional: 0
  ref: ref<any>
)
  -> ResourcePage
```

#### `stdlib/types`

`bd types`.

```lumen!
---: List the types declared in the scope.
readonly operation stdlib.types(
  ---: Where to look.
  scope: Scope,

  ---: Show required sections for each issue type.
  sections?: bool
)
  -> [ TypeSummary ]
```

##### `TypeSummary`

What `stdlib.types` answers, one per resource type the scope knows.

```lumen!
---: One resource type the scope knows.
type stdlib.TypeSummary = {
  ---: The type path, such as `issue/Bug`.
  type: PathString,

  ---: The type's one-line description.
  about?: text,

  ---: The types it extends, nearest first.
  supertypes?: [ PathString ],

  ---: True for a type no resource can have directly, such as `issue/Dependency`.
  abstract?: bool,

  ---: How many live resources have it, when the scope counts them.
  count?: integer
}
```

#### `stdlib/comment`

`bd comment`. Also `bd comments add`.

```lumen!
---: "Add a comment to a resource."
---extern.cli.aliases: ["/comments/add"]
---extern.cli.name: "comment"
operation stdlib.comment(
  ---: "The resource to comment on."
  ---extern.cli.positional: 0
  target: ref<any>,
  ---: "The comment text."
  ---extern.cli.positional: 1
  ---extern.cli.source: {"file": "file", "stdin": true}
  body: text,
  ---: "Displayed comment author, independent of the caller"
  author?: text
)
  -> rep<Comment>
```

#### `stdlib/comments`

`bd comments`.

```lumen!
---: View the comments on a resource.
readonly operation stdlib.comments(
  ---: Where to look.
  scope: Scope,

  ---: The id.
  ---extern.cli.positional: 0
  ref?: ref<any>
)
  -> [ rep<Comment> ]
```

#### `stdlib/tag`

`bd tag`.

```lumen!
---: Add a label to a resource.
operation stdlib.tag(
  ---: The id.
  ---extern.cli.positional: 0
  ref: ref<any>,

  ---: The label.
  ---extern.cli.positional: 1
  label: text
)
  -> LabelChange
```

##### `LabelChange` and `LabelCount`

```lumen!
---: What happened to one label on one resource.
type stdlib.LabelChange = {
  ---: The resource.
  target: ref<any>,

  ---: The label.
  label: text,

  ---: What changed. `unchanged` means it already had the label, or never had it.
  change: "added" | "removed" | "unchanged"
}
```

```lumen!
---: One label and how many resources carry it.
type stdlib.LabelCount = {
  ---: The label.
  label: text,

  ---: How many live resources carry it.
  count: integer
}
```

#### `stdlib/link`

`bd link`.

```lumen!
---: Link two issues with a dependency.
operation stdlib.link(
  ---: The edge's source.
  ---extern.cli.positional: 0
  source: ref<any>,

  ---: The edge's target.
  ---extern.cli.positional: 1
  target: ref<any>,

  ---: Dependency type (blocks|tracks|related|parent-child|discovered-from).
  ---extern.cli.short: t
  ---extern.cli.default: "blocks"
  type?: issue.DependencyType
)
  -> GraphEdge
```

##### `DependencyType`

The CLI word for a dependency's type. Each names the `issue` relationship type of the same name: `parent-child` is `issue/ParentChild`.

```lumen!
---: The CLI word for a dependency type; each names the type of the same name (`blocks` is `issue/Blocks`).
type issue.DependencyType =
  "blocks" | "conditional-blocks" | "waits-for" | "parent-child" | "related" | "discovered-from"
  | "replies-to" | "relates-to" | "duplicates" | "supersedes" | "authored-by" | "assigned-to"
  | "approved-by" | "attests" | "tracks" | "until" | "caused-by" | "validates" | "delegated-from"
```

#### `stdlib/children`

`bd children`.

```lumen!
---: "List child beads of a parent."
---extern.cli.name: "children"
readonly operation stdlib.children(
  ---: "Where to look."
  scope: Scope,
  ---: "parent"
  ---extern.cli.positional: 0
  parent: ref<Issue>,
  ---: "limit"
  limit?: integer,
  ---: "options"
  options?: DesiredListRequest,
  ---: "decorate"
  decorate?: bool,
  ---: "hierarchy"
  hierarchy?: bool
)
  -> [ DesiredIssueRow ] | DesiredListPage
```

#### `stdlib/export`

`bd export`.

```lumen!
---: "Read issues and relations for JSONL export."
---extern.cli.name: "export"
readonly operation stdlib.export(
  ---: "Where to look."
  scope: Scope,
  ---: "all"
  all?: bool,
  ---: "includeInfra"
  includeInfra?: bool,
  ---: "includeMemories"
  includeMemories?: bool,
  ---: "where"
  where?: Filter,
  ---: "limit"
  limit?: integer
)
  -> DesiredExport
```

#### `stdlib/import`

`bd import`.

```lumen!
---: Import issues from a JSONL file or stdin into the database.
operation stdlib.import(
  ---: The export stream. bd reads it from the file, or `-` for stdin.
  ---extern.cli.source: { file: "input", stdin: true }
  data: text,

  ---: Import rows even when older than the local issue (required to restore an older snapshot).
  allowStale?: bool,

  ---: Skip lines whose title matches an existing open issue.
  dedup?: bool
)
  -> ImportAck
```

#### `stdlib/batch`

`bd batch`.

```lumen!
---: Run multiple write operations in a single database transaction.
operation stdlib.batch(
  ---: The writes. bd parses its line script into them.
  ---extern.cli.source: { file: "file", stdin: true }
  items: [ BatchItem ],

  ---: All items commit, or none do.
  ---extern.cli.default: true
  atomic?: bool,

  ---: "DOLT_COMMIT message (default: 'bd: batch N ops by <actor>')."
  ---extern.cli.short: m
  message?: string
)
  -> [ BatchResult ]
```

#### `stdlib/relationships`

No command: hidden. New in this design, not a v0 operation: it is the generic read of the relationships around a set of resources, which `bd show`'s dependency and dependent lists need (*The three issue reads*). It has no bd command of its own because `bd show` and `bd dep list` reach it through `expand`. Second pass, with relationships.

```lumen!
---: The relationships around resources.
---extern.cli.hidden: true
readonly operation stdlib.relationships(
  ---: The resources.
  refs: [ ref<any> ],

  ---: Which relationships.
  where?: QueryExpr
)
  -> [ GraphEdge ]
```

#### `stdlib/createGraph`

Reached by `bd create --graph`.

```lumen!
---: "Create resources and the relationships between them as one act: `bd create --graph`. Owned by the batch design."
---extern.cli.modeOf: { of: "stdlib/create", flag: "graph" }
operation stdlib.createGraph(
  ---: "The plan: nodes and edges, joined by plan-local keys."
  ---extern.cli.source: { file: "graph" }
  plan: GraphPlan
)
  -> GraphResult
```

A graph plan's later nodes and edges use ids the plan creates. The general form is a `batch/run` batch, whose calls use earlier calls' results: see the batch package (`specs/src/packages/batch/batch.lumen.md`), *Batches: calls that use earlier results*. `batch/run` replaces `stdlib/batch` (Donna, 2026-12-12). `bd batch` moves to it when the batch package's blocks are generated; until then this file names `stdlib/batch`.

##### `GraphPlan` and `GraphResult`

The input and answer of `stdlib.createGraph` (`bd create --graph`). These carry what its callers use today (*Notes on the draft*); the batch design owns their final shape.

```lumen!
---: Resources to create and the relationships between them, joined by plan-local keys.
type stdlib.GraphPlan = {
  ---: The resources to create.
  nodes: [ GraphPlanNode ],

  ---: The relationships to create, each end a key from `nodes` or an existing id.
  edges: [ GraphPlanEdge ]
}
```

```lumen!
---: One resource to create in a graph plan.
type stdlib.GraphPlanNode = {
  ---: The plan-local key; edges and the answer name the node by it.
  key: string,

  ---: The resource type, such as `issue/Task`.
  type: PathString,

  ---: The resource body.
  body: any,

  ---: The resource's metadata.
  metadata?: Metadata
}
```

```lumen!
---: One relationship to create in a graph plan.
type stdlib.GraphPlanEdge = {
  ---: The relationship type, such as `issue/Blocks`.
  type: PathString,

  ---: "The source end: a node key, or the id of an existing resource."
  source: string,

  ---: "The target end: a node key, or the id of an existing resource."
  target: string,

  ---: The relationship's metadata.
  metadata?: Metadata
}
```

```lumen!
---: "What a graph plan created: each node key with the id it got."
type stdlib.GraphResult = {
  ---: Each node key, with the id it got.
  ids: { ...: ref<any> },

  ---: The relationships created, in plan order.
  edges: [ ref<any> ]
}
```

#### `stdlib/label/add`

`bd label add`.

```lumen!
---: Add one or more labels to one or more resources.
operation stdlib.label.add(
  ---: The resources.
  ---extern.cli.positional: 0
  refs: [ ref<any> ],

  ---: The labels, comma-separated.
  ---extern.cli.positional: 1
  labels: [ text ]
)
  -> [ LabelChange ]
```

#### `stdlib/label/remove`

`bd label remove`.

```lumen!
---: Remove one or more labels from one or more resources.
operation stdlib.label.remove(
  ---: The resources.
  ---extern.cli.positional: 0
  refs: [ ref<any> ],

  ---: The labels, comma-separated.
  ---extern.cli.positional: 1
  labels: [ text ],

  ---: Remove every label that starts with this prefix, instead of one exact label.
  prefix?: string
)
  -> [ LabelChange ]
```

#### `stdlib/label/list`

`bd label list`.

```lumen!
---: List the labels on a resource.
readonly operation stdlib.label.list(
  ---: Where to look.
  scope: Scope,

  ---: The id.
  ---extern.cli.positional: 0
  ref?: ref<any>
)
  -> [ text ]
```

#### `stdlib/label/listAll`

`bd label list-all`.

```lumen!
---: List all unique labels in the database.
readonly operation stdlib.label.listAll(
  ---: Where to look.
  scope: Scope
)
  -> [ LabelCount ]
```

#### `stdlib/dep/relate`

`bd dep relate`.

```lumen!
---: Create a bidirectional relates_to link between issues.
operation stdlib.dep.relate(
  ---: The id1.
  ---extern.cli.positional: 0
  a: ref<any>,

  ---: The id2.
  ---extern.cli.positional: 1
  b: ref<any>
)
  -> GraphEdge
```

#### `stdlib/dep/unrelate`

`bd dep unrelate`.

```lumen!
---: Remove a relates_to link between issues.
operation stdlib.dep.unrelate(
  ---: The id1.
  ---extern.cli.positional: 0
  a: ref<any>,

  ---: The id2.
  ---extern.cli.positional: 1
  b: ref<any>
)
  -> DeleteResult
```

#### `stdlib/kv/get`

`bd kv get`.

```lumen!
---: Get a value by key.
readonly operation stdlib.kv.get(
  ---: Where to look.
  scope: Scope,

  ---: The key.
  ---extern.cli.positional: 0
  key: string
)
  -> KvEntry
```

#### `stdlib/kv/set`

`bd kv set`.

```lumen!
---: Set a key-value pair.
operation stdlib.kv.set(
  ---: The scope to write in.
  scope: Scope,

  ---: The key.
  ---extern.cli.positional: 0
  key: string,

  ---: The value.
  ---extern.cli.positional: 1
  value: string
)
  -> KvEntry
```

#### `stdlib/kv/clear`

`bd kv clear`.

```lumen!
---: Delete a key-value pair.
operation stdlib.kv.clear(
  ---: The scope to write in.
  scope: Scope,

  ---: The key.
  ---extern.cli.positional: 0
  key: string
)
  -> DeleteResult
```

#### `stdlib/kv/list`

`bd kv list`.

```lumen!
---: List all key-value pairs.
readonly operation stdlib.kv.list(
  ---: Where to look.
  scope: Scope,

  ---: List only keys starting with this prefix (filtered in SQL where supported).
  prefix?: string
)
  -> [ KvEntry ]
```

#### `stdlib/events/tail`

`bd events tail`.

```lumen!
---: Print journal records after a sequence number (JSON lines).
readonly operation stdlib.events.tail(
  ---: Where to look.
  scope: Scope,

  ---: With --follow, exit when stdin closes (for parent-process lifecycle tracking).
  exitOnStdinEof?: bool,

  ---: Keep printing new records as they are committed (Ctrl-C to stop).
  follow?: bool,

  ---: Maximum number of records to return (0 = no limit).
  limit?: integer,

  ---: Return records with seq greater than this value.
  since?: integer
)
  -> Page<ChangeEvent>
```

#### `stdlib/events/export`

`bd events export`.

```lumen!
---: Print the entire journal from the beginning (JSON lines).
readonly operation stdlib.events.export(
  ---: Where to look.
  scope: Scope,

  ---: Maximum number of records to return (0 = no limit).
  limit?: integer
)
  -> Page<ChangeEvent>
```

#### `stdlib/metadata/compareAndSet`

No command: hidden.

```lumen!
---: Set a metadata value only if it still holds the expected one. No bd command calls it today.
---extern.cli.hidden: true
operation stdlib.metadata.compareAndSet(
  ---: The resource.
  ref: ref<any>,

  ---: The metadata key.
  key: string,

  ---: The value it must hold now; absent means it must be unset.
  expected?: any,

  ---: The value to set.
  value: any
)
  -> rep<any>
```

### `issue`

Operations that need issue meaning: the writes `issue/Issue` registers, status and close, readiness, claims, blocking, gates, molecules, dependencies.

#### `issue/create`

The create `issue/Issue` registers (*Type-owned writes*): `bd create` for the default type, and `bd create <issue type>`. It has no command of its own: until the type-dispatch hint exists it carries a hidden stand-in name, `create-issue`, because two operations can't share the command `create`. It extends `stdlib/create`'s signature, so `stdlib/create` for an issue type passes its arguments here unchanged. `type` is a type path; the CLI's type words (`IssueType`, below) resolve to it.

```lumen!
---: Create an issue (or several, from a markdown file); the create `issue/Issue` registers.
---extern.cli.name: "create-issue"
---extern.cli.hidden: true
operation issue.create(
  ---: The scope to create the issue in.
  scope: Scope,

  ---: The issue's type path; absent, the scope's `defaultType`. At the CLI, a type word (`bug`) or `--type`.
  ---extern.cli.short: t
  type?: PathString,

  ---: The body that defines `type`; absent, the service resolves it from `type`.
  authority?: Authority,

  ---: More properties, in the type's shape (a JSON object at the CLI); a typed parameter sets the same property.
  ---extern.cli.flag: properties
  body?: any,

  ---: The id to give the new issue; absent, the service mints one.
  ---extern.cli.flag: id
  requestedId?: RequestedId,

  ---: A replay key; a repeated create with the same key answers the first result.
  idempotencyKey?: IdempotencyKey,

  ---: The title.
  ---extern.cli.positional: 0
  ---extern.cli.flag: title
  title?: string,

  ---: Acceptance criteria.
  acceptance?: text,

  ---: Allow empty description input from stdin or file.
  allowEmptyDescription?: bool,

  ---: Append to existing notes (with newline separator).
  appendNotes?: text,

  ---: Assignee.
  ---extern.cli.short: a
  assignee?: string,

  ---: Additional context for the issue.
  context?: text,

  ---: Defer until date (issue hidden from bd ready until then).
  ---extern.cli.hidden: true
  defer?: Timestamp,

  ---: "Dependencies, as `type:id` or a bare id (`blocked-by:bd-20,discovered-from:bd-15`); `blocks:id` reverses."
  deps?: [ string ],

  ---: Issue description.
  ---extern.cli.short: d
  ---extern.cli.source: { file: "body-file", stdin: true }
  ---extern.cli.flag: description
  ---extern.cli.aliases: [ "body", "message" ]
  description?: text,

  ---: Design notes.
  ---extern.cli.source: { file: "design-file" }
  ---extern.cli.flag: design
  design?: text,

  ---: Due date/time.
  due?: Timestamp,

  ---: Create as ephemeral (short-lived, subject to TTL compaction).
  ephemeral?: bool,

  ---: Time estimate in minutes (e.g., 60 for 1 hour).
  ---extern.cli.short: e
  estimate?: integer,

  ---: Entity URI who caused this event (requires --type=event).
  eventActor?: text,

  ---: Event category (e.g., patrol.muted, agent.started) (requires --type=event).
  eventCategory?: text,

  ---: Event-specific JSON data (requires --type=event).
  eventPayload?: text,

  ---: Entity URI or bead ID affected (requires --type=event).
  eventTarget?: text,

  ---: External reference (e.g., 'gh-9', 'jira-ABC', Linear URL).
  externalRef?: string,

  ---: "Create one issue per ## heading (### fields attach to that issue)."
  ---extern.cli.short: f
  file?: string,

  ---: Force creation even if prefix doesn't match database prefix.
  force?: bool,

  ---: Labels (comma-separated).
  ---extern.cli.short: l
  ---extern.cli.aliases: [ "label" ]
  labels?: [ string ],

  ---: Set custom metadata (JSON object, or @file.json to read from file).
  metadata?: Metadata,

  ---: "Molecule type: swarm (multi-agent), patrol (recurring ops), work (default)."
  molType?: MolType,

  ---: Skip Dolt commit history without making GC-eligible (for permanent agent beads).
  noHistory?: bool,

  ---: Don't inherit labels from parent issue.
  noInheritLabels?: bool,

  ---: Notes.
  notes?: text,

  ---: Parent issue ID for hierarchical child (e.g., 'bd-a3f8e9').
  parent?: ref<Issue>,

  ---: Priority (0-4 or P0-P4, 0=highest).
  ---extern.cli.short: p
  ---extern.cli.default: 2
  priority?: Priority,

  ---: Target repository for issue (overrides auto-routing).
  repo?: string,

  ---: Output only the issue ID (for scripting).
  silent?: bool,

  ---: Required skills for this issue.
  skills?: [ text ],

  ---: Link to specification document.
  specId?: string,

  ---: Initial status.
  ---extern.cli.short: s
  status?: IssueStatus,

  ---: "Storage class: versioned, unversioned, or ephemeral (default: storage-class.<type> config, else versioned)."
  storageClass?: "versioned" | "unversioned" | "ephemeral",


  ---: Validate description contains required sections for issue type.
  validate?: bool,

  ---: Spawner issue ID to wait for (creates waits-for dependency for fanout gate).
  waitsFor?: ref<Issue>,

  ---: "Gate type: all-children (wait for all) or any-children (wait for first)."
  ---extern.cli.default: "all-children"
  waitsForGate?: "all-children" | "any-children",

  ---: "Wisp type for TTL-based compaction: heartbeat, ping, patrol, gc_report, recovery, error, escalation."
  wispType?: WispType
)
  -> rep<any>
```

##### `Priority`

```lumen!
---: An issue's priority, 0 (P0, the highest) to 4.
---jsonschema: { minimum: 0, maximum: 4 }
type Priority is integer
```

##### `IssueStatus`

A status is a provider-configured label, so this is a string, not a closed set. The built-in ones are `open`, `in_progress`, `blocked`, `deferred`, `closed`, `pinned` and `hooked`.

```lumen!
---: An issue's status label, such as `open` or `in_progress`; the provider may define more.
---jsonschema: { minLength: 1 }
type IssueStatus is string
```

##### `WispType`

```lumen!
---: An ephemeral issue's kind, which sets how long it lives before compaction.
type WispType = "heartbeat" | "ping" | "patrol" | "gc_report" | "recovery" | "error" | "escalation"
```

#### `issue/update`

The update `issue/Issue` registers (*Type-owned writes*): `bd update` with any flag `stdlib/update` doesn't have. It extends `stdlib/update`'s signature, and answers `failed` for a ref that isn't an issue. It takes `claim` and `ttl` itself (folded from `issue/claim`, 2026-12-12), so a claim combines with other changes and with several ids. Like `issue/create`, it carries a hidden stand-in name (`update-issue`) until the type-dispatch hint exists.

```lumen!
---: Update one or more issues; the update `issue/Issue` registers.
---extern.cli.name: "update-issue"
---extern.cli.hidden: true
operation issue.update(
  ---: The id.
  ---extern.cli.positional: 0
  refs: [ ref<any> ],

  ---: Properties to set, merged into each body (a JSON object at the CLI).
  set?: any,

  ---: Properties to remove from each body.
  unset?: [ FieldPath ],

  ---: Change only an issue that satisfies this filter; otherwise its outcome is `blocked`.
  precondition?: Filter,

  ---: Acceptance criteria.
  ---extern.cli.aliases: [ "acceptance-criteria" ]
  acceptance?: text,

  ---: Add labels (repeatable).
  ---extern.cli.short: l
  addLabel?: [ string ],

  ---: Allow empty description replacement when reading from stdin or file.
  allowEmptyDescription?: bool,

  ---: Append to existing notes (with newline separator).
  appendNotes?: text,

  ---: Assignee ('', '-' or whitespace-only text unassigns).
  ---extern.cli.short: a
  assignee?: string,

  ---: Set gate await_id (e.g., GitHub run ID for gh:run gates).
  awaitId?: string,

  ---: Claim each issue for the caller, in the same write as the other changes (`bd update --claim`).
  claim?: bool,

  ---: "Clear the notes field (--notes '' is refused: an empty value is usually a dead command substitution)."
  clearNotes?: bool,

  ---: Defer until this time. bd's `--defer ''` sends `unset` of `defer` instead.
  ---extern.cli.hidden: true
  defer?: Timestamp,

  ---: Issue description.
  ---extern.cli.short: d
  ---extern.cli.source: { file: "body-file", stdin: true }
  ---extern.cli.flag: description
  ---extern.cli.aliases: [ "body", "message" ]
  description?: text,

  ---: Design notes.
  ---extern.cli.source: { file: "design-file" }
  ---extern.cli.flag: design
  design?: text,

  ---: Due time. bd's `--due ''` sends `unset` of `due` instead.
  due?: Timestamp,

  ---: Mark issue as ephemeral (wisp) - not exported to JSONL.
  ephemeral?: bool,

  ---: Time estimate in minutes (e.g., 60 for 1 hour).
  ---extern.cli.short: e
  estimate?: integer,

  ---: External reference (e.g., 'gh-9', 'jira-ABC', Linear URL).
  externalRef?: string,

  ---: "Override refusals: let -a/--assignee overwrite another actor's live in_progress claim."
  force?: bool,

  ---: Clear no-history flag (re-enable Dolt commit history).
  history?: bool,

  ---: Apply the update only if the current assignee equals this value (--if-assignee '' requires unassigned).
  ifAssignee?: string,

  ---: Apply the write only if the issue's current revision equals this value.
  ifRevision?: Rev,

  ---: Apply the update only if the current status equals this value.
  ifStatus?: IssueStatus,

  ---: Set custom metadata (JSON object, or @file.json to read from file).
  metadata?: Metadata,

  ---: Mark issue as no-history (skip Dolt commits, not GC-eligible).
  noHistory?: bool,

  ---: Replace the notes; needs --force over non-empty notes (--clear-notes clears, --append-notes appends).
  notes?: text,

  ---: New parent; reparents the issue. bd's `--parent ''` sends `unset` of `parent`, which removes the edge.
  parent?: ref<Issue>,

  ---: Mark issue as persistent (promote wisp to regular issue).
  persistent?: bool,

  ---: Priority (0-4 or P0-P4, 0=highest).
  ---extern.cli.short: p
  priority?: Priority,

  ---: Remove labels (repeatable).
  removeLabel?: [ string ],

  ---: Claude Code session ID for status=closed (or set CLAUDE_SESSION_ID or CLAUDE_CODE_SESSION_ID env var).
  session?: text,

  ---: Set labels, replacing all existing (repeatable).
  setLabels?: [ string ],

  ---: Set metadata key=value (repeatable, e.g., --set-metadata team=platform).
  setMetadata?: [ string ],

  ---: Link to specification document.
  specId?: string,

  ---: New status.
  ---extern.cli.short: s
  status?: IssueStatus,

  ---: New title.
  title?: string,

  ---: "With `claim`: the claim's lease expires this long from now, instead of after the default lease length."
  ttl?: Duration,

  ---: New type path; at the CLI, a type word (`bug` is `issue/Bug`).
  ---extern.cli.short: t
  type?: PathString,

  ---: Remove metadata key (repeatable, e.g., --unset-metadata team).
  unsetMetadata?: [ string ]
)
  -> [ stdlib.UpdateOutcome ]
```

#### `issue/ready`

`bd ready`.

```lumen!
---: Show ready work (open, no active blockers).
operation issue.ready(
  ---: Which resources. bd builds it from the filter flags (G2); nothing is hidden by default.
  ---extern.cli.filters: { from: "issue/Issue" }
  where?: stdlib.QueryExpr,

  ---: Atomically claim the first ready issue matching the filters.
  claim?: bool,

  ---: Show dependency-aware reasoning for why issues are ready or blocked.
  explain?: bool,

  ---: Find molecules ready for gate-resume dispatch.
  gated?: bool,

  ---: Include issues with future defer_until timestamps.
  includeDeferred?: bool,

  ---: Maximum issues to show (use 0 for unlimited).
  ---extern.cli.short: n
  ---extern.cli.default: 100
  limit?: integer,

  ---: Filter to steps within a specific molecule.
  mol?: ref<Molecule>,

  ---: Display issues as a plain numbered list.
  plain?: bool,

  ---: "Sort policy: priority (default), hybrid, oldest."
  ---extern.cli.short: s
  ---extern.cli.default: "priority"
  sort?: ReadySort,

  ---: "With --claim: the claim's lease expires this long from now."
  ttl?: Duration,

  ---: Projects each resource. The selector flags and the text selector send it (G3).
  select?: selector
)
  -> ResourcePage
```

##### `ReadySort`

`priority` puts the highest priority first, `hybrid` orders by priority and then by age within a priority, and `oldest` puts the oldest first.

```lumen!
---: How ready work is ordered.
type issue.ReadySort = "priority" | "hybrid" | "oldest"
```

#### `issue/blocked`

`bd blocked`.

```lumen!
---: "Show blocked issues."
---extern.cli.name: "blocked"
readonly operation issue.blocked(
  ---: "options"
  options?: DesiredBlockedRequest,
  ---: "ids"
  ids?: [ string ],
  ---: "raw"
  raw?: bool
)
  -> [ DesiredBlocked ] | DesiredBlockedFlags
```

##### `BlockedIssue`

```lumen!
---: An issue that is blocked, and what blocks it.
type issue.BlockedIssue = {
  ---: The issue.
  issue: rep<Issue>,

  ---: The open issues it waits on.
  blockedBy: [ ref<Issue> ]
}
```

#### `issue/status`

`bd status`. Also `bd stats`.

```lumen!
---: Show issue database overview and statistics.
---extern.cli.aliases: [ "/stats" ]
readonly operation issue.status(
  ---: Which resources. bd builds it from the filter flags (G2); nothing is hidden by default.
  ---extern.cli.filters: { from: "issue/Issue" }
  where?: stdlib.QueryExpr,

  ---: Show issues assigned to current user.
  assigned?: bool,

  ---: Skip git activity summary (faster).
  noActivity?: bool,

  ---: Skip blocked-count computation (faster on large rigs; not supported in proxied-server mode).
  noBlocked?: bool
)
  -> StatusSummary
```

##### `StatusSummary`

What `issue.status` (`bd status`) answers. The status counts overlap the others: a closed gate is in `closed` and in `gates`.

```lumen!
---: How many issues there are, by status and by kind.
type issue.StatusSummary = {
  ---: Every issue, of every status.
  total: integer,

  ---: How many have each status, keyed by status label.
  byStatus: { ...: integer },

  ---: How many are ready to work; absent when blocking was not computed.
  ready?: integer,

  ---: How many are blocked; absent when blocking was not computed.
  blocked?: integer,

  ---: How many are pinned.
  pinned: integer,

  ---: How many epics have every child closed.
  epicsCloseable: integer,

  ---: How many are gates, of any status.
  gates: integer,

  ---: How many are templates, of any status.
  templates: integer,

  ---: The mean time from create to close, in hours.
  averageLeadTimeHours?: number
}
```

#### `issue/close`

`bd close`. Also `bd done`.

```lumen!
---: "Close one or more issues."
---extern.cli.aliases: ["/done"]
---extern.cli.name: "close"
operation issue.close(
  ---: "The id."
  ---extern.cli.positional: 0
  refs?: [ ref<Issue> ],
  ---: "Reason for closing."
  ---extern.cli.short: "r"
  ---extern.cli.source: {"file": "reason-file", "stdin": true}
  ---extern.cli.flag: "reason"
  ---extern.cli.aliases: ["comment", "message", "resolution"]
  reason?: text,
  ---: "Claude Code session ID (or set CLAUDE_SESSION_ID or CLAUDE_CODE_SESSION_ID env var)."
  session?: text,
  ---: "Require this exact decimal revision token."
  ifRevision?: string,
  ---: "Override the applicable lifecycle policy."
  force?: bool,
  ---: "Return newly unblocked dependents."
  suggestNext?: bool,
  ---: "Advance to the next molecule step."
  continue?: bool,
  ---: "Only report the next step without claiming it."
  noAuto?: bool
)
  -> [ DemoWriteIssue ] | DemoCloseFollowup
```

#### `issue/reopen`

`bd reopen`.

```lumen!
---: "Reopen one or more closed issues."
---extern.cli.name: "reopen"
operation issue.reopen(
  ---: "The id."
  ---extern.cli.positional: 0
  refs?: [ ref<Issue> ],
  ---: "Reason for reopening."
  ---extern.cli.short: "r"
  reason?: text,
  ---: "Require this exact decimal revision token."
  ifRevision?: string
)
  -> [ DemoWriteIssue ]
```

#### `issue/assign`

`bd assign`.

```lumen!
---: "Assign an issue to someone."
---extern.cli.name: "assign"
operation issue.assign(
  ---: "The issue."
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "Who to assign it to; empty clears it."
  ---extern.cli.positional: 1
  assignee: string,
  ---: "Require this exact decimal revision token."
  ifRevision?: string,
  ---: "Override the applicable lifecycle policy."
  force?: bool
)
  -> DemoWriteIssue
```

#### `issue/priority`

`bd priority`.

```lumen!
---: Set the priority of an issue.
operation issue.priority(
  ---: The issue.
  ---extern.cli.positional: 0
  ref: ref<Issue>,

  ---: The new priority.
  ---extern.cli.positional: 1
  priority: Priority
)
  -> rep<Issue>
```

#### `issue/q`

`bd q`.

```lumen!
---: "Quick capture: create issue and output only ID."
operation issue.q(
  ---: The title.
  ---extern.cli.positional: 0
  title?: string,

  ---: Labels.
  ---extern.cli.short: l
  labels?: [ string ],

  ---: Parent issue ID for hierarchical child (e.g., 'bd-a3f8e9').
  parent?: ref<Issue>,

  ---: Priority (0-4 or P0-P4).
  ---extern.cli.short: p
  ---extern.cli.default: 2
  priority?: Priority,

  ---: Issue type.
  ---extern.cli.short: t
  ---extern.cli.default: "task"
  type?: IssueType
)
  -> ref<Issue>
```

##### `IssueType`

The CLI word for an issue's type. Each names the `issue` type of the same name: `bug` is `issue/Bug`.

```lumen!
---: The CLI word for an issue type; each names the type of the same name (`bug` is `issue/Bug`).
type issue.IssueType =
  "bug" | "feature" | "task" | "epic" | "chore" | "decision" | "spike" | "story" | "milestone"
  | "message" | "molecule" | "gate" | "event"
```

#### `issue/note`

`bd note`.

```lumen!
---: Append a note to an issue.
operation issue.note(
  ---: The issue.
  ---extern.cli.positional: 0
  ref: ref<Issue>,

  ---: The text to append to its notes.
  ---extern.cli.positional: 1
  ---extern.cli.source: { file: "file", stdin: true }
  text: text
)
  -> rep<Issue>
```

#### `issue/defer`

`bd defer`.

```lumen!
---: Defer one or more issues for later.
operation issue.defer(
  ---: The id.
  ---extern.cli.positional: 0
  refs?: [ ref<Issue> ],

  ---: Record why this issue is being deferred (appended to notes).
  reason?: text,

  ---: Defer until specific time (e.g., +1h, tomorrow, next monday).
  until?: Timestamp
)
  -> [ rep<Issue> ]
```

#### `issue/undefer`

`bd undefer`.

```lumen!
---: Undefer one or more issues (restore to open).
operation issue.undefer(
  ---: The id.
  ---extern.cli.positional: 0
  refs?: [ ref<Issue> ]
)
  -> [ rep<Issue> ]
```

#### `issue/unclaim`

`bd unclaim`.

```lumen!
---: Release a claimed issue.
operation issue.unclaim(
  ---: The id.
  ---extern.cli.positional: 0
  refs?: [ ref<Issue> ],

  ---: Release the claim even if held by a different actor (admin/reaper use).
  force?: bool,

  ---: Only release if still assigned to this assignee.
  ifAssignee?: string,

  ---: Reason for unclaiming.
  ---extern.cli.short: r
  reason?: text
)
  -> [ rep<Issue> ]
```

#### `issue/heartbeat`

`bd heartbeat`. Also `bd hb`.

```lumen!
---: Refresh the lease on an issue you hold in_progress.
---extern.cli.aliases: [ "/hb" ]
operation issue.heartbeat(
  ---: The id.
  ---extern.cli.positional: 0
  ref: ref<Issue>,

  ---: The refreshed lease expires this long from now.
  ttl?: Duration
)
  -> rep<Issue>
```

#### `issue/reclaim`

`bd reclaim`.

```lumen!
---: "Revert stale-lease in_progress issues back to ready (dead-worker recovery)."
---extern.cli.name: "reclaim"
operation issue.reclaim(
  ---: "Grace period after expiration in nanoseconds."
  graceNanos: integer,
  ---: "Preview the matching stale leases."
  dryRun?: bool,
  ---: "Constrain stale leases by ids."
  ids?: [ string ],
  ---: "Constrain stale leases by assignees."
  assignees?: [ string ],
  ---: "Constrain stale leases by labels."
  labels?: [ string ],
  ---: "Constrain stale leases by labelsAny."
  labelsAny?: [ string ],
  ---: "Constrain stale leases by excludeLabels."
  excludeLabels?: [ string ],
  ---: "Include stale leases granted by other replicas."
  anyReplica?: bool
)
  -> [ DemoReclaimedLease ]
```

#### `issue/promote`

`bd promote`.

```lumen!
---: "Promote a wisp to a permanent bead."
---extern.cli.name: "promote"
operation issue.promote(
  ---: "The wisp id."
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "Reason for promotion."
  ---extern.cli.short: "r"
  reason?: text
)
  -> DemoWriteIssue
```

#### `issue/setState`

`bd set-state`.

```lumen!
---: Set operational state (creates event + updates label).
operation issue.setState(
  ---: The issue.
  ---extern.cli.positional: 0
  ref: ref<Issue>,

  ---: The dimension and its new value, as `<dimension>=<value>`.
  ---extern.cli.positional: 1
  assignment: string,

  ---: Reason for the state change (recorded in event).
  reason?: text
)
  -> StateChange
```

##### `StateChange`

```lumen!
---: One state dimension's change on an issue.
type issue.StateChange = {
  ---: The issue.
  issue: ref<Issue>,

  ---: The dimension, such as `patrol`.
  dimension: text,

  ---: The value before; absent when the dimension was unset.
  before?: text,

  ---: The value now.
  after: text,

  ---: The event that records the change.
  event?: ref<Event>
}
```

#### `issue/state`

`bd state`.

```lumen!
---: Query the current value of a state dimension.
readonly operation issue.state(
  ---: The issue id.
  ---extern.cli.positional: 0
  ref: ref<Issue>,

  ---: The dimension.
  ---extern.cli.positional: 1
  dimension: text
)
  -> text
```

#### `issue/purge`

`bd purge`.

```lumen!
---: Delete closed ephemeral beads to reclaim space.
operation issue.purge(
  ---: Actually purge (without this, shows preview).
  ---extern.cli.short: f
  force?: bool,

  ---: Purge at most N beads this run, oldest-closed first (0 = no limit).
  limit?: integer,

  ---: Only purge beads closed more than N ago (e.g., 7d, 2w, 30, 36h).
  olderThan?: Duration,

  ---: Only purge beads matching ID glob pattern (e.g., *-wisp-*).
  pattern?: string,

  ---: Retire every purged id with a permanent tombstone so it can never be created again (see --help).
  retainIds?: bool,

  ---: Select every closed row in the wisps table, including --no-history beads (requires --older-than or --pattern).
  wispsPlane?: bool
)
  -> ops.PurgeReport
```

#### `issue/readyCount`

No command: hidden.

```lumen!
---: How many issues are ready.
---extern.cli.hidden: true
readonly operation issue.readyCount(
  ---: Which issues to consider.
  where?: stdlib.QueryExpr
)
  -> integer
```

#### `issue/epic/status`

`bd epic status`.

```lumen!
---: Show epic completion status.
readonly operation issue.epic.status(
  ---: Show only epics eligible for closure.
  eligibleOnly?: bool
)
  -> [ EpicProgress ]
```

##### `EpicProgress`

```lumen!
---: An epic and how far its children are.
type issue.EpicProgress = {
  ---: The epic.
  epic: rep<Epic>,

  ---: How many children it has.
  totalChildren: integer,

  ---: How many of them are closed.
  closedChildren: integer,

  ---: True when every child is closed, so the epic can close.
  closeable: bool
}
```

#### `issue/dep/add`

`bd dep add`.

```lumen!
---: Add a dependency.
operation issue.dep.add(
  ---: "The issue that depends: the edge's source."
  ---extern.cli.positional: 0
  source: ref<Issue>,

  ---: "The issue it depends on: the edge's target."
  ---extern.cli.positional: 1
  ---extern.cli.flag: blocked-by
  ---extern.cli.aliases: [ "depends-on" ]
  target: ref<Issue>,

  ---: Read dependency edges from JSONL file, or '-' for stdin.
  file?: string,

  ---: On bulk --file adds, skip per-edge cycle checks and the post-add cycle warning.
  noCycleCheck?: bool,

  ---: Dependency type (blocks|tracks|related|parent-child|discovered-from|until|caused-by|validates|relates-to|supersedes).
  ---extern.cli.short: t
  ---extern.cli.default: "blocks"
  type?: DependencyType
)
  -> rep<Dependency>
```

#### `issue/dep/remove`

`bd dep remove`. Also `bd dep rm`.

```lumen!
---: Remove a dependency.
---extern.cli.aliases: [ "/dep/rm" ]
operation issue.dep.remove(
  ---: "The issue that depends: the edge's source."
  ---extern.cli.positional: 0
  source: ref<Issue>,

  ---: "The issue it depended on: the edge's target."
  ---extern.cli.positional: 1
  target: ref<Issue>
)
  -> DeleteResult
```

#### `issue/dep/list`

`bd dep list`.

```lumen!
---: "List dependencies or dependents of one or more issues."
---extern.cli.name: "dep list"
readonly operation issue.dep.list(
  ---: "The issue id."
  ---extern.cli.positional: 0
  refs?: [ ref<Issue> ],
  ---: "Direction: 'down' (dependencies), 'up' (dependents)."
  ---extern.cli.default: "down"
  direction?: DepDirection,
  ---: "type"
  type?: string
)
  -> [ DesiredRelated ] | [ DesiredEdgeAnchor ]
```

##### `DepDirection`

```lumen!
---: "Which way to walk dependencies: `down` to what an issue depends on, `up` to what depends on it."
type issue.DepDirection = "down" | "up" | "both"
```

#### `issue/dep/tree`

`bd dep tree`.

```lumen!
---: "Show dependency tree."
---extern.cli.name: "dep tree"
readonly operation issue.dep.tree(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "maxDepth"
  maxDepth?: integer,
  ---: "direction"
  direction?: DepDirection,
  ---: "status"
  status?: string,
  ---: "maxRows"
  maxRows?: integer,
  ---: "maxRowsSource"
  maxRowsSource?: string
)
  -> [ DesiredTreeNode ]
```

##### `DependencyTreeNode`

`issue.dep.tree` answers its tree flat, depth first: each row names its parent row's issue and its depth.

```lumen!
---: One row of a dependency tree, depth first.
type issue.DependencyTreeNode = {
  ---: The issue at this row.
  issue: rep<Issue>,

  ---: Its depth; the root is 0.
  depth: integer,

  ---: The issue one level up; absent on the root.
  parent?: ref<Issue>,

  ---: The dependency type of the edge from the parent.
  edge?: DependencyType,

  ---: True when the walk stopped here at its depth limit.
  truncated?: bool,

  ---: True on a row for an issue already shown earlier; it has no rows below it.
  repeated?: bool
}
```

#### `issue/dep/cycles`

`bd dep cycles`.

```lumen!
---: "Detect dependency cycles."
---extern.cli.name: "dep cycles"
readonly operation issue.dep.cycles(
  ---: "includeTracks"
  includeTracks?: bool
)
  -> [ DesiredCycle ]
```

#### `issue/dep/count`

No command: hidden.

```lumen!
---: How many dependency edges match.
---extern.cli.hidden: true
readonly operation issue.dep.count(
  ---: Which edges to count.
  where?: stdlib.QueryExpr
)
  -> integer
```

#### `issue/gate/create`

`bd gate create`.

```lumen!
---: Create a gate that blocks an issue.
operation issue.gate.create(
  ---: Condition identifier (run ID, PR number, etc.).
  awaitId?: string,

  ---: Issue ID to block (required).
  blocks?: ref<Issue>,

  ---: Reason for the gate.
  ---extern.cli.short: r
  reason?: text,

  ---: GitHub repository the gh:run/gh:pr condition is checked in (OWNER/REPO or HOST/OWNER/REPO).
  repo?: string,

  ---: Timeout duration (e.g., 2h, 30m).
  timeout?: Duration,

  ---: "Custom gate title (default: 'Gate: <type>')."
  title?: string,

  ---: Gate type (human, timer, gh:run, gh:pr).
  ---extern.cli.short: t
  ---extern.cli.default: "human"
  type?: GateType
)
  -> rep<Gate>
```

##### `GateType` and `GateCheckScope`

```lumen!
---: What a gate waits for.
type issue.GateType = "human" | "timer" | "gh:run" | "gh:pr" | "mail"
```

```lumen!
---: Which gates a check evaluates; `gh` is both GitHub kinds, `bead` a gate waiting on an issue.
type issue.GateCheckScope = "gh" | "gh:run" | "gh:pr" | "timer" | "bead" | "all"
```

#### `issue/gate/list`

`bd gate list`.

```lumen!
---: List gate issues.
readonly operation issue.gate.list(
  ---: Which resources. bd builds it from the filter flags (G2); nothing is hidden by default.
  ---extern.cli.filters: { from: "issue/Issue" }
  where?: stdlib.QueryExpr,

  ---: The issue id.
  ---extern.cli.positional: 0
  ref?: ref<Issue>,

  ---: Limit results (default 50).
  ---extern.cli.short: n
  ---extern.cli.default: 50
  limit?: integer
)
  -> ResourcePage
```

#### `issue/gate/check`

`bd gate check`.

```lumen!
---: Evaluate gates and close resolved ones.
operation issue.gate.check(
  ---: Escalate failed/expired gates.
  ---extern.cli.short: e
  escalate?: bool,

  ---: Limit results (default 100).
  ---extern.cli.short: l
  ---extern.cli.default: 100
  limit?: integer,

  ---: Gate type to check (gh, gh:run, gh:pr, timer, bead, all).
  ---extern.cli.short: t
  type?: GateCheckScope
)
  -> [ GateCheck ]
```

##### `GateCheck`

```lumen!
---: What one gate check found.
type issue.GateCheck = {
  ---: The gate.
  gate: ref<Gate>,

  ---: The outcome.
  result: "cleared" | "pending" | "expired" | "error",

  ---: Why, in words, when the gate did not clear.
  detail?: text
}
```

#### `issue/gate/addWaiter`

`bd gate add-waiter`.

```lumen!
---: Add a waiter to a gate.
operation issue.gate.addWaiter(
  ---: The gate id.
  ---extern.cli.positional: 0
  gate: ref<Gate>,

  ---: The waiter.
  ---extern.cli.positional: 1
  waiter: text
)
  -> rep<Gate>
```

#### `issue/mol/burn`

`bd mol burn`.

```lumen!
---: "Delete a molecule without creating a digest."
---extern.cli.name: "mol burn"
operation issue.mol.burn(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "Confirm deletion of the molecule."
  force: bool
)
  -> DesiredBurn
```

#### `issue/mol/current`

`bd mol current`.

```lumen!
---: "Read the graph for a molecule progress report."
---extern.cli.name: "mol current"
readonly operation issue.mol.current(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>
)
  -> DesiredGraph
```

##### `MoleculeProgress` and `MoleculeStep`

What `issue.mol.current` answers: where each molecule's work stands, step by step.

```lumen!
---: Where a molecule's work stands, step by step.
type issue.MoleculeProgress = {
  ---: The molecule.
  molecule: ref<Molecule>,

  ---: Its title.
  title: text,

  ---: Who it is assigned to.
  assignee?: string,

  ---: The step in progress.
  current?: ref<Issue>,

  ---: The next step to work.
  next?: ref<Issue>,

  ---: Every step, in order.
  steps: [ MoleculeStep ],

  ---: How many steps are closed.
  completed: integer,

  ---: How many steps there are.
  total: integer
}
```

```lumen!
---: One step of a molecule and where it stands.
type issue.MoleculeStep = {
  ---: The step.
  issue: ref<Issue>,

  ---: Where it stands.
  state: "done" | "current" | "ready" | "blocked" | "pending"
}
```

#### `issue/mol/distill`

`bd mol distill`.

```lumen!
---: Extract a formula from an existing epic.
operation issue.mol.distill(
  ---: The epic id.
  ---extern.cli.positional: 0
  epic: ref<Epic>,

  ---: The formula name.
  ---extern.cli.positional: 1
  formula?: string,

  ---: Replace value with {{variable}} placeholder (variable=value).
  var?: [ string ]
)
  -> Formula
```

##### `Formula`

What `issue.mol.distill` answers: a molecule turned into a reusable formula.

> **Open** — A formula is a file in bd today, not a resource. Whether it becomes one is the formula design (`bd formula`, not measured yet). Until then the service hands back the formula's text and the CLI writes it.

```lumen!
---: A reusable formula, distilled from a molecule.
type issue.Formula = {
  ---: The formula's name.
  name: text,

  ---: The formula's source text.
  source: text
}
```

#### `issue/mol/progress`

`bd mol progress`.

```lumen!
---: Show molecule progress summary.
readonly operation issue.mol.progress(
  ---: The molecule id.
  ---extern.cli.positional: 0
  ref?: ref<Molecule>
)
  -> MoleculeStats
```

##### `MoleculeStats`

What `issue.mol.progress` answers: counts only, without loading the steps, for a molecule too large to list.

```lumen!
---: A molecule's progress as counts.
type issue.MoleculeStats = {
  ---: The molecule.
  molecule: ref<Molecule>,

  ---: Its title.
  title: text,

  ---: How many steps there are.
  total: integer,

  ---: How many are closed.
  completed: integer,

  ---: How many are in progress.
  inProgress: integer,

  ---: The first step in progress.
  current?: ref<Issue>,

  ---: When the first step closed.
  firstClosedAt?: Timestamp,

  ---: When the last step closed.
  lastClosedAt?: Timestamp
}
```

#### `issue/mol/squash`

`bd mol squash`.

```lumen!
---: "Check for ephemeral steps. Only molecules with nothing to squash are supported."
---extern.cli.name: "mol squash"
operation issue.mol.squash(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "keepChildren"
  keepChildren?: bool,
  ---: "summary"
  summary?: string
)
  -> DesiredSquash
```

#### `issue/mol/advance`

No command: hidden.

```lumen!
---: Advance a molecule to its next step. No bd command calls it today.
---extern.cli.hidden: true
operation issue.mol.advance(
  ---: The molecule.
  ref: ref<Molecule>
)
  -> rep<Molecule>
```

#### `issue/duplicates`

`bd duplicates`. In `issue` (Donna, 2026-12-12): duplicates are judged on issue fields, so this is not a generic read.

```lumen!
---: Find and optionally merge duplicate issues.
operation issue.duplicates(
  ---: Automatically merge all duplicates.
  autoMerge?: bool
)
  -> [ DuplicateGroup ]
```

#### `issue/findDuplicates`

`bd find-duplicates`. Also `bd find-dups`. In `issue`, with `duplicates`.

```lumen!
---: Find semantically similar issues using text analysis or AI.
---extern.cli.aliases: [ "/find-dups" ]
readonly operation issue.findDuplicates(
  ---: Where to look.
  scope: Scope,

  ---: Which resources. bd builds it from the filter flags (G2); nothing is hidden by default.
  ---extern.cli.filters: { from: "issue/Issue" }
  where?: QueryExpr,

  ---: Maximum number of pairs to show.
  ---extern.cli.short: n
  ---extern.cli.default: 50
  limit?: integer,

  ---: "Detection method: mechanical, ai."
  ---extern.cli.default: "mechanical"
  method?: "mechanical" | "ai",

  ---: AI model to use (only with --method ai; default from config ai.model).
  model?: string,

  ---: Similarity threshold (0.0-1.0, lower = more results).
  ---extern.cli.default: 0.5
  threshold?: number
)
  -> [ SimilarPair ]
```

#### `issue/edit`

`bd edit`. In `issue` (Donna, 2026-12-12): every field it edits is an issue field.

It is a one-field wrapper around `update`: bd opens `$EDITOR` on the field and sends what comes back as an update of that field. So nothing on the wire needs it; it stays an operation only if a client other than bd wants it. Otherwise it moves to *Not here* as a bd-only command.
```lumen!
---: Edit an issue field in $EDITOR.
operation issue.edit(
  ---: The id.
  ---extern.cli.positional: 0
  ref?: ref<any>,

  ---: Edit the acceptance criteria.
  acceptance?: bool,

  ---: Edit the description (default).
  description?: bool,

  ---: Edit the design notes.
  design?: bool,

  ---: Edit the notes.
  notes?: bool,

  ---: Edit the title.
  title?: bool
)
  -> rep<any>
```

#### `issue/recomputeBlocked`

`bd recompute-blocked`. In `issue` (Donna, 2026-12-12): `is_blocked` is issue state.

```lumen!
---: Recompute is_blocked for all issues (repairs stale flags after a pull).
operation issue.recomputeBlocked()
  -> RecomputeReport
```

#### `issue/orphans`

`bd orphans`. Moved from `stdlib` (2026-12-12): "open", "close" and commit references are issue meaning.

```lumen!
---: Identify orphaned issues (referenced in commits but still open).
operation issue.orphans(
  ---: Which resources. bd builds it from the filter flags (G2); nothing is hidden by default.
  ---extern.cli.filters: { from: "issue/Issue" }
  where?: QueryExpr,

  ---: Show full commit information.
  details?: bool,

  ---: Close orphaned issues with confirmation.
  ---extern.cli.short: f
  fix?: bool
)
  -> ResourcePage
```

### `memory`

Memories. bd's commands for them are top-level (`bd remember`), so the package mounts at the root like the others.

#### `memory/remember`

`bd remember`.

```lumen!
---: Store a persistent memory.
operation memory.remember(
  ---: What to remember.
  ---extern.cli.positional: 0
  text: markdown,

  ---: Store even when the write would cross the memories.budget-chars corpus budget (no effect when the budget is unset).
  force?: bool,

  ---: Explicit key for the memory (auto-generated from content if not set).
  key?: string
)
  -> rep<Memory>
```

#### `memory/forget`

`bd forget`.

```lumen!
---: Remove a persistent memory.
operation memory.forget(
  ---: The memory, by its key; a memory's key is its id.
  ---extern.cli.positional: 0
  key: ref<Memory>
)
  -> DeleteResult
```

#### `memory/memories`

`bd memories`.

```lumen!
---: List or search persistent memories.
readonly operation memory.memories(
  ---: The search.
  ---extern.cli.positional: 0
  search?: string
)
  -> [ MemorySummary ]
```

#### `memory/recall`

`bd recall`.

```lumen!
---: Retrieve a specific memory.
readonly operation memory.recall(
  ---: The memory, by its key; a memory's key is its id.
  ---extern.cli.positional: 0
  key: ref<Memory>
)
  -> MemoryView
```

#### `memory/prime`

`bd prime`.

```lumen!
---: Output AI-optimized workflow context.
readonly operation memory.prime(
  ---: Output default content (ignores PRIME.md override).
  export?: bool,

  ---: Force full CLI output (ignore MCP detection).
  full?: bool,

  ---: Wrap output in the SessionStart hook JSON envelope (Claude Code, Gemini CLI, Codex).
  hookJson?: bool,

  ---: Cap injected persistent memories to N entries (0 = unlimited; falls back to the prime.max-memories config key).
  maxMemories?: integer,

  ---: Cap the total bytes of injected memory entries, at whole-memory boundaries.
  maxMemoryChars?: integer,

  ---: Force MCP mode (minimal output).
  mcp?: bool,

  ---: Output only persistent memories for compact hook contexts.
  memoriesOnly?: bool,

  ---: Omit the persistent memories section (ignored when --memories-only is set, which wins).
  noMemories?: bool,

  ---: Stealth mode (no git operations, flush only).
  stealth?: bool
)
  -> Prime
```

##### `Prime`

```lumen!
---: The context an agent loads at the start of a session.
type memory.Prime = {
  ---: The context, as Markdown.
  context: markdown
}
```

### `ops`

Service operations: health, settings, maintenance.

#### `ops/ping`

`bd ping`.

```lumen!
---: Check database connectivity.
readonly operation ops.ping()
  -> HealthReport
```

#### `ops/config/list`

`bd config list`.

```lumen!
---: List all configuration.
readonly operation ops.config.list()
  -> [ ConfigEntry ]
```

#### `ops/config/get`

`bd config get`.

```lumen!
---: Get a configuration value.
readonly operation ops.config.get(
  ---: The setting's key.
  ---extern.cli.positional: 0
  key: string
)
  -> ConfigEntry
```

#### `ops/config/set`

`bd config set`.

```lumen!
---: Set a configuration value.
operation ops.config.set(
  ---: The setting's key.
  ---extern.cli.positional: 0
  key: string,

  ---: The value.
  ---extern.cli.positional: 1
  value: string,

  ---: Allow writing secret keys to git-tracked config files (use with caution).
  forceGitTracked?: bool
)
  -> ConfigEntry
```

#### `ops/config/unset`

`bd config unset`.

```lumen!
---: Delete a configuration value.
operation ops.config.unset(
  ---: The setting's key.
  ---extern.cli.positional: 0
  key: string
)
  -> ConfigUnset
```


##### `ConfigUnset`

```lumen!
---: What unsetting a setting did.
type ops.ConfigUnset = {
  ---: The setting's key.
  key: ConfigKey,

  ---: True when it was set before.
  removed: bool
}
```

### Notes on the draft

**`bd batch`, `bd create --graph` and asbuilt `applyBatch`** (measured 2026-12-11).

**`bd batch` over BDP today.** It works, partly. bd lowers each line to a Core write and sends them all as one `stdlib/batch` call: `update` lines (status, priority, title only) become `patch` items, and `create` lines become `create` items. It refuses the whole batch, naming the line, for anything that is issue behavior: `close`, `dep add`, `dep remove`, and an `update` of `assignee`. It never calls asbuilt `applyBatch`.

**Who calls `applyBatch`: one command.** `bd create --graph <file>` is the only caller in bd, on both the direct and the served path. Outside bd, gc is the only caller: its molecule pour and its dispatch build a graph plan and run `bd create --graph plan.json --json`, optionally with `--ephemeral` or `--no-history` (gc checkout of 2026-06; re-check against current gc).

**What a graph plan uses.** gc's plan is `{nodes, edges}`, and bd turns it into `applyBatch` items in five passes:

| pass | item kind | what it carries |
|---|---|---|
| 1 | `create` | one per node: title, type, priority, description, labels, metadata, and a plan-local `key`; `metadata_refs` may name another node's key |
| 2 | `dep_add` | parent-child, one per node with a parent (by key or by id) |
| 3 | `dep_add` | the plan's explicit edges, typed (`blocks`, `tracks`, and the formula's own types), each end by key or by id, with edge metadata |
| 4 | `dep_add` | each node's inline deps, `blocks` by default |
| 5 | `update` | the assignee, only for nodes marked `assign_after_create`: assigned last, once the graph exists |

The answer gc reads is one map: each key to the id it got.

**Used:** `create`, `dep_add`, and `update` for the assignee only. **Never used:** `close`, or any other `update` field. **Load-bearing:** the keys (nodes and edges refer to rows made earlier in the same request), all-or-nothing, and the key → id map in the answer.

**So the minimal subset is not a batch: it is "create a graph".** Nodes (resources to create, each with a key) and edges (relationships between them, each end a key or an existing id), applied as one act, answering the key → id map. Proposal: give it its own operation and leave the general batch AST alone for now:

```lumen
---: Create resources and the relationships between them as one act, or none of them.
---extern.cli.modeOf: { of: "stdlib/createResource", flag: "graph" }
---bdp.path: stdlib/createGraph
operation createGraph(
    ---extern.cli.source: { file: "graph" }
    plan: GraphPlan
  ) -> GraphResult
```

> **Handed off** — Donna, 2026-12-11: Donna and Rachel take the pen on the batch design. Working with Rachel on the one-line operations that wrap a read or an update, they found that an operation body written with Lumen's existing call syntax lowers to the mini-AST that feeds batch. So the wrappers and batch are one design. This section stays as measured input to it: what `applyBatch`'s one caller really uses (keys, all-or-nothing, the key → id map) and the `createGraph` idea. Brianna and Donna stay on breadth.

Input for the batch design (was: decisions for Donna):
1. **`createGraph` as its own operation, instead of a batch AST.** Declared since: `stdlib/createGraph`. It covers every measured use of `applyBatch`. `bd batch` keeps its partial `stdlib/batch` route and its refusals.
2. **Generic or issue.** Nodes and edges are resources and relationships, so `stdlib`, with parent-child and `blocks` as relationship types. That makes it the first user of the relationships tranche.
3. **`assign_after_create`.** It exists so a worker sees the assignment only once the graph is whole. In one transaction that ordering is invisible, unless an event fires per item. Keep it as a node flag, or drop it if the graph appears all at once anyway.
4. **The storage tier.** `--ephemeral` and `--no-history` choose where the whole graph lives. Keep them as parameters of `createGraph`.

### Not here

- **Local commands:** `bd context`, `bd version`, `bd sql`, `bd backup status`. They never reach the store over BDP. `getContext` is gone (*Before the first operation*).
- **Not measured yet.** bd's served front door permits about 35 more store-touching commands that the replay never probed, so they have no operation here yet: `statuses`, `state list`, `epic close-eligible`, `graph check`, `gate show`, `gate resolve`, `label propagate`, `label rename`, `mol bond`, `mol pour`, `mol ready`, `mol seed`, `mol show`, `mol stale`, `mol last-activity`, `mol wisp` (4), `todo` (4), `human` (5), `provenance` (3), `formula` (4), `swarm` (2), `events prune`, `audit` (2). (`edit`, `note`, `priority`, `tag`, `q`, `kv`, `versions`, `label list-all` and `events export` were added in the 2026-12-11 scrub: bd already routes them over BDP.) Next: probe them, then give each an operation.
- **Folded into another operation:** asbuilt `listBlockingAnnotations` into `issue/blocked`; `claimNextIssue` into `issue/ready` (G1's `claim`); `batchCloseIssues` into `issue/close`; `batchCreateIssues` and `applyBatch` into `stdlib/createGraph`; `listEvents` and `watchEvents` into `stdlib/events/tail`.

## Types the signatures name

> **Open** — Brianna, 2026-12-11, at Donna's ask: "get all of the type definitions done in asdesired." Every type a signature names is declared, here or in a package, and the CI build checks it (*How this file is checked*). Shapes follow what bd prints today (its `internal/types` structs), renamed to camelCase and to Core's words (`source` and `target`, not `from` and `to`).

**Where a type lives.** This file's modules stand for the four packages. A type the package already declares is **named, not copied**: `issue.Issue`, `stdlib.Comment`, `memory.Memory`, `ops.ConfigEntry`, and the rest. A copy would be a second declaration of one name, and the schema bundles resolve a name to its first declarer. asdesired sorts before `issue`, so a copy here would quietly take `Issue` away from the `issue` package. A change this design wants in an existing type is listed below as a change to that package (*Changes to existing types*), not made here.

**How a type is named.** A dotted declaration name puts a type in its module, as it does an operation: `type issue.Priority` is `Priority` in module `issue` (Donna, 2026-12-11, donnabox/lumen#63). A signature names a type from its own module bare, and one from another module qualified: `issue.update` answers `[ stdlib.UpdateOutcome ]`. Core is the prelude, so Core's names are always bare: `Scope`, `Timestamp`, `rep<T>`. The module is not wire: every schema name is the bare name.

**House style:** a type is declared right after the declaration that first uses it: after the operation that first names it, or after the type that first nests it. So the new types now sit in *The design*, beside their operations. This section keeps only where types live and how they are named.

**The types the signatures name, by where they are declared:**

| declared in | types |
|---|---|
| Core (the prelude) | `Problem`, `ProjectedResource`, `PathString`, `Scope`, `selector`, `SortKey`, `FieldPath`, `ResourcePage`, `Page<T>`, `ChangeEvent`, `ExportRecord`, `ImportAck`, `DeleteResult`, `Rev`, `Timestamp`, `Duration`, `Metadata`, `ref<T>`, `rep<T>` |
| the `stdlib` package | `QueryExpr`, `Comment`, `KvEntry`, `DuplicateGroup`, `SimilarPair`, `LintResult`, `Subgraph`, `GraphEdge`, `BatchItem`, `BatchResult`, `DeleteOutcome`, `MissingRef`, `text` |
| the `issue` package | `Issue`, `Epic`, `Gate`, `Molecule`, `Dependency`, `MolType` |
| the `memory` package | `Memory`, `MemorySummary`, `MemoryView`, `markdown` |
| the `ops` package | `HealthReport`, `ConfigKey`, `ConfigEntry`, `RecomputeReport`, `PurgeReport` |
| this file, new | the 33 beside their first use, in *The design* |

### Changes to existing types

What this design wants in types the packages already declare. Each is a change to that package's file, made when the package adopts this design.

- **`issue.Issue`:** `status` becomes `IssueStatus` and `priority` becomes `Priority`, so a filter and a parameter name the same type as the property.
- **`issue.Gate`:** `awaitType` becomes `GateType`.
- **`stdlib.DeleteOutcome`** gains `failed` in `status` and `problem?: Problem`, as `UpdateOutcome` has, so a registered delete that faults settles its own ref and not the call.
- **`issue.Issue` registers its writes** (*Type-owned writes*): `bdp.create: issue/create` and `bdp.update: issue/update`. Its subtypes (`issue/Task`, `issue/Bug`, …) inherit them.
- **`issue.Issue` publishes its default filter** for the override flag, once that is designed (*Lists show everything*): not closed, not a template, not a gate, not an infra type, not a wisp.
- **`issue.Issue` property filters (G2).** The filter flags `stdlib.list` folds into `where` are declared on the properties they test, as `extern.cli.filters` (*G2*). Declared: 22 filter flags; the ones still undeclared are listed under *What the report leaves open*.

## How this file is checked

Run `scripts/bdp-asdesired-vendor.sh BDP_CHECKOUT LUMEN_CHECKOUT` after editing the declarations.
The compiler emits complete operation members and the corresponding source type expressions.
Bazel checks the source and generated bytes against PIN. The native validation bundles
also constrain result shapes such as the literal dry-run markers.

## Full drafts

> **Note** — Since the first-draft signatures (above), these sections keep their reasoning and their flag tables; their fences are illustrative and use the old names (`showResources` is now `stdlib/show`, `countResources` is `stdlib/count`, `addComment` is `stdlib/comment`). The signature of record is in *The design*.

> **Open** — Drafts by Brianna, 2026-12-11, for Donna's review. The keyword follows the B2 ruling (lumen#49): `readonly operation` for a read, `operation` for a write. These fences are illustrative (```lumen, not ```lumen!), so the build does not read them; the signatures of record in *The design* are built and checked.

### The first four: `show`, `list`, `query`, `count`

> **Open** — Drafts by Brianna, 2026-12-11. Donna's target: an AUTOMATED 1:1 projection of `bd show|list|query|count` to `show|list|query|count`, where the hints alone say how every CLI flag and argument lowers to the operation's parameters. Each draft below lists every flag of its command and where it goes.

Four hint kinds carry the lowering. Three are ruled (G2, G3, G4); the fourth is new here:
- **filters (G2):** a flag that tests one property becomes one condition in `where`.
- **selectors (G3):** a flag that changes what comes back sends a Core `selector`.
- **source (G4):** a flag that reads a value from a file or stdin.
- **New: what text output needs.** bd's text rendering reads data the JSON answer leaves out. That is why text `bd show` makes three reads and text `bd list` calls `listDependencies` (below). Proposal: a type-level hint, `extern.cli.textSelector`, the selector the client sends whenever it prints text. It is data the service handles (G3), asked for by the output mode instead of by a flag.

```yaml
# on BeadType issue/Issue
extern:
  cli:
    textSelector: { expand: [ "dependencies", "dependents", "comments" ] }
```

#### `showResources`: `bd show`

What causes the `queryIssues` call: `--current`. bd first finds "my current issue" (in progress and assigned to me, else hooked to me, else the last issue this workspace touched), then shows it. The draft gives `show` a `current` parameter, so the service does the finding in the same request. The last-touched fallback is a file in bd's workspace, so it stays in bd: when `current` finds nothing, bd shows the last-touched id with a second call. That second call happens only in the fallback.

```lumen
---: Show resources by id, or the caller's current one.
---extern.cli.name: "show"
---extern.cli.aliases: [ "view" ]
---bdp.path: stdlib/showResources
readonly operation showResources(
    ---: Where to look.
    scope: Scope,

    ---: The ids. bd takes them from the positional arguments and from each `--id`.
    ---extern.cli.positional: 0
    ---extern.cli.flag: id
    refs?: [ ref<any> ],

    ---: |
      Show the caller's current resource instead of `refs`: the one in progress and assigned to
      the caller, else the one hooked to the caller. The caller is the request's actor.
    ---extern.cli.flag: current
    current?: bool,

    ---: Read each resource as it was at this revision instead of now.
    ---extern.cli.flag: as-of
    asOf?: string,

    ---: Projects each resource. The selector flags and the text selector send it.
    select?: selector
  )
  ---: The resources found, in the order asked, and the refs that matched nothing.
  -> ShowResult

---: What `showResources` answers: hits in order, and the misses apart.
type ShowResult {
  found: [ ProjectedResource ],
  missing: [ ref<any> ]
}
```

| bd flag | lowers to | how |
|---|---|---|
| `<id>...`, `--id` | `refs` | positional rest, plus the flag (both feed one parameter) |
| `--current` | `current` | parameter; bd's last-touched fallback stays client-side |
| `--as-of` | `asOf` | parameter |
| `--include-comments` | `select: {expand: [comments]}` | selector (G3) |
| `--include-dependents` | `select: {expand: [dependents]}` | selector (G3) |
| `--refs` | `select: {expand: [referencedBy]}` | selector (G3) |
| `--children` | `select: {expand: [children]}` | selector (G3) |
| `--thread` | `select: {expand: [thread]}` | selector (G3) |
| `--brief-deps` | `select: {omit: [the dependency rows' text]}` | selector (G3) |
| `--no-relationships`, `--no-inbound`, `--no-outbound` | `select: {omit: [...]}` | selector (G3) |
| `--head`, `--comments-tail` | a limit inside an expand | selector (G3, ruled); needs a selector that limits an expanded list |
| `--watch` | `pull` on the resource's feed | not a parameter (G3) |
| text output | `textSelector` | the new hint |
| `--short`, `--long`, `--local-time`, `--output-mode` | — | printing only |

#### `listResources`: `bd list`

What causes the `listDependencies` call: text output. `bd list` prints a tree by default (`--tree` is on), and to draw it bd reads the outgoing dependency edges of every listed issue: to nest children under parents, order siblings, and mark blocked issues and gates. `--format` and `--pretty` read the same edges. With `textSelector`, the edges come back in the list's own answer, expanded on each resource, and the second call goes away.

```lumen
---: The current resources in `scope` matching `where`, in `sort` order: the first in the reply, and a channel holding them all.
---extern.cli.name: "list"
---bdp.path: stdlib/listResources
readonly operation listResources(
    ---: Where to look.
    scope: Scope,

    ---: |
      Which resources. Absent lists every current resource. bd builds it from the filter
      flags (G2) and the type's default hiding, joined with `all`.
    ---extern.cli.filters: { from: "issue/Issue" }
    where?: QueryExpr,

    ---: Sort keys, primary first, as Core's `SortKey`.
    ---extern.cli.flag: sort
    sort?: [ SortKey ],

    ---: Projects each resource. The selector flags and the text selector send it.
    select?: selector,

    ---: The most resources in the reply. `0` sends none and opens the channel.
    ---extern.cli.flag: limit
    ---extern.cli.short: n
    ---extern.cli.default: 50
    limit?: integer
  )
  ---: The first matching resources, and when more remain the channel holding them all.
  -> ResourcePage
```

| bd flags | lower to | how |
|---|---|---|
| `--status`, `--type`, `--assignee`, `--priority`, `--id`, `--title`, `--external-ref`, `--mol-type`, `--wisp-type` | `compare` (`eq`, or `in` for a comma list) | G2 filter |
| `--title-contains`, `--desc-contains`, `--notes-contains`, `--external-contains`, `--spec` (prefix) | `matches` | G2 filter |
| `--priority-min/-max`, `--created-*`, `--updated-*`, `--closed-*`, `--defer-*`, `--due-*` | `compare` `ge` / `le` | G2 filter; bd normalizes dates, including relative ones (`+6h`) |
| `--no-assignee`, `--empty-description`, `--deferred`, `--pinned`, `--no-pinned` | `missing` / `has` / `compare` | G2 filter |
| `--exclude-type`, `--exclude-label` | `not` around `in` | G2 filter with `negate` (count's Decision 2) |
| `--label`, `--label-any`, `--no-labels`, `--label-pattern`, `--label-regex`, `--parent`, `--no-parent` | a condition across a relationship (`via`) | waits on the issue type hierarchy |
| `--metadata-field`, `--has-metadata-key` | a condition whose field comes from the value | open (count's table) |
| `--where FIELD OP VALUE` | one `cond`, as written | a raw condition: the flag already speaks `where` |
| `--overdue` | `due < now AND not closed` | G2 filter with a computed value: Decision 2 |
| `--ready` | "no active blockers" | Decision 3 |
| `--all`, `--include-gates`, `--include-infra`, `--include-templates`, `--include-ephemeral`, `--include-all-types` | lift parts of the default hiding | Decision 1 |
| `--sort`, `--reverse` | `sort` | Decision 4 |
| `--limit`, `--max-rows` | `limit`; `--max-rows` checks the count client-side | `0` maps to "no limit, pull to the end" |
| `--cursor` | `pull` on the channel | not a parameter |
| `--brief`, `--skip-labels`, `--include-comments` | `select` | selector (G3) |
| text output (tree), `--format`, `--pretty`, `--deps` | `textSelector` (edges) | the new hint |
| `--watch` | `pull` on a feed | not a parameter (G3) |
| `--offset` | — | gone: not portable |
| `--flat`, `--tree`, `--long`, `--no-pager`, `--output-mode` | — | printing only |

#### `queryResources`: `bd query`

```lumen
---: The current resources matching a `bd query` expression: the first in the reply, and a channel holding them all.
---extern.cli.name: "query"
---bdp.path: stdlib/queryResources
readonly operation queryResources(
    ---: Where to look.
    scope: Scope,

    ---: The expression, in the query language, as typed.
    ---extern.cli.positional: 0
    q: string,

    ---: Include closed resources even when the expression does not test status or close time.
    ---extern.cli.flag: all
    ---extern.cli.short: a
    all?: bool,

    ---: Sort keys, primary first, as Core's `SortKey`.
    ---extern.cli.flag: sort
    sort?: [ SortKey ],

    ---: The most resources in the reply. `0` sends none and opens the channel.
    ---extern.cli.flag: limit
    ---extern.cli.short: n
    ---extern.cli.default: 50
    limit?: integer
  )
  ---: The first matching resources, and when more remain the channel holding them all.
  -> ResourcePage
```

| bd flag | lowers to | how |
|---|---|---|
| `<expression>` | `q` | positional, passed through as text |
| `--all` | `all` | parameter |
| `--sort`, `--reverse` | `sort` | Decision 4 |
| `--limit` | `limit` | as `list` |
| `--cursor` | `pull` on the channel | not a parameter |
| `--offset` | — | gone: not portable |
| `--long`, `--parse-only`, `--output-mode` | — | printing only; `--parse-only` needs bd's own parser |

`q` is text, as in asbuilt: the service parses it. That is what makes the projection automatic: a positional string to a string parameter, and the `bdp` client needs no parser. bd keeps its parser only for `--parse-only`.

#### `countResources`: `bd count`

Drafted below, under `countResources`: `where` from the filter flags (the same G2 table as `list`), plus `groupBy` from `--by-*`.

#### Decisions for Donna

1. **Default hiding, declared on the type.** *Superseded 2026-12-12: nothing is hidden by default, and one flag applies the type's published filter (*Lists show everything*).* `bd list` hides closed issues, templates, gates, infra types and wisps unless a flag lifts each part. For the projection to be automatic, that has to be a hint, not bd code. Proposal: `extern.cli.defaultFilters` on Issue, a list of `{ where: QueryExpr, liftedBy: [flags] }`, which the client ANDs into `where` unless one of its lifting flags is set. `--all` lifts them all.
2. **Filters with a computed value.** `--overdue` is `due < now`. Proposal: a G2 filter's value may be the token `now`, which the client fills in. Relative dates (`+6h`, `tomorrow`) are the same case.
3. **`--ready` on `list`.** "No active blockers" is issue meaning, and `where` can't say it without a property that holds it. Proposal: Issue gains a derived, read-only property, `blocked: bool`, which the service computes (asbuilt's readiness query already does), so `--ready` is a G2 filter, `blocked eq false`. This is a type-hierarchy question, so it is Brianna's to settle with the Issue types.
4. **Sort names.** `--sort priority` names a property. Proposal: a property hint `extern.cli.sortAs: "priority"` with a default direction, so `created`, `updated` and `closed` stay newest-first and `--reverse` flips it.
5. **`showResources.current` is issue meaning in a generic operation.** "In progress" and "hooked" are issue statuses. Accept it for the bootstrap, as `ready`'s `claim` was accepted, or move `--current` to an issue operation that `show` calls as a mode (G1).

### `countResources` (replaces `countIssues` and `stdlib/count`)

How many resources match, and, when asked, how many fall in each group. It is generic: nothing in it needs to know what an issue is. `bd count` calls it.

It starts from asbuilt `countIssues`, not from `stdlib/count`, in three ways:
- **It can group.** asbuilt answers `{total, groups}`; `stdlib/count` answers a bare integer and cannot group. bd's `--by-*` flags need groups, so `groupBy` is back, as a field path rather than a closed list of names.
- **`total` is not the sum of the groups.** A field that holds a list (labels, later) puts one resource in several groups. The service counts `total` once.
- **The filters are one `where`, not 33 parameters.** bd turns its filter flags into a `QueryExpr` (G2: the flags come from the counted type's property hints). The service sees one predicate.

```lumen
---: How many current resources in `scope` match `where`, and with `groupBy`, how many in each group.
---extern.cli.name: "count"
---bdp.path: stdlib/countResources
readonly operation countResources(
    ---: Where to count.
    scope: Scope,

    ---: |
      Which resources to count. Absent counts every current resource in `scope`. bd builds it
      from the counted type's filter flags (G2), so `bd count --status open` sends a `compare`.
    ---extern.cli.flag: where
    ---extern.cli.filters: { from: "issue/Issue" }
    where?: QueryExpr,

    ---: |
      Group the count by the value at this field. Absent, the answer carries `total` only.
    ---extern.cli.hidden: true
    groupBy?: FieldPath
  )
  ---: The count.
  -> ResourceCount

---: The size of a matching set, and its groups when `groupBy` asked for them.
type ResourceCount {
  ---: How many resources match. Never the sum of `groups`: a list field puts one resource in several groups.
  total: integer,

  ---: |
    One entry per distinct value at `groupBy`, present exactly when `groupBy` was sent. A value
    no matching resource holds is absent, not zero. A resource with no value at the field is
    counted under `key: null`.
  groups?: [ CountGroup ]
}

---: One group of a grouped count.
type CountGroup {
  ---: The value at `groupBy`, as stored. bd names it as it always has (`P1`, `(unassigned)`).
  key: any,
  ---: How many matching resources hold it.
  count: integer
}
```

**How bd's flags reach it.** Every flag of `bd count` either builds `where`, picks `groupBy`, or only prints:

| bd flags | reach the operation as | status |
|---|---|---|
| `--status`, `--priority`, `--type`, `--assignee`, `--id`, `--title` | a `compare` filter from an Issue property (G2) | ready |
| `--title-contains`, `--desc-contains`, `--notes-contains` | a `matches` filter, substring | ready; bd's are case-insensitive and `matches` has no case option (Decision 3) |
| `--priority-min`, `--priority-max`, `--created-*`, `--updated-*`, `--closed-*` | `compare` `ge` / `le` filters; bd normalizes the dates first | ready |
| `--no-assignee`, `--empty-description` | a `missing` filter | ready |
| `--exclude-status`, `--exclude-type` | `not` around an `in` filter | needs a negation hint on `CliFilter` (Decision 2) |
| `--include-ephemeral`, `--include-infra` | bd's own default exclusions, lowered into `where`; the operation has no defaults | ready: bd already does this |
| `--label`, `--label-any`, `--no-labels`, `--parent`, `--no-parent` | a filter across a relationship | waits on the issue type hierarchy (below) |
| `--metadata-field`, `--has-metadata-key` | a filter whose field comes from the value (`key=value`) | open: a hint that takes the field from the value |
| `--by-status`, `--by-priority`, `--by-type`, `--by-assignee` | `groupBy` with that property's path | needs a group-flag hint (Decision 1) |
| `--by-label` | — | refused over BDP until labels are a field: bd already refuses it |
| `--output-mode` | — | printing only (G3) |

**bd today.** bd already sends `stdlib/count` with `where`, and already sends `groupBy` with a field path as a trial behind the setting `bdp.count-groupby`, reading `{total, groups: [{key, count}]}`. This draft makes the trial the design. The client change is dropping the setting.

**Decisions for Donna:**
1. **A group flag.** `groupBy` takes a field path, but bd spells it as one flag per property (`--by-status`). Proposal: a property hint `extern.cli.groupFlag: "by-status"` on the Issue properties that can group, read the way G2 reads filters. The alternative is a single `--group-by status` flag, which changes bd's surface.
2. **Negated filters.** `--exclude-status a,b` is `not (status in [a, b])`. Proposal: `CliFilter` gains `negate: true`, so the flag is declared as a filter like the others.
3. **Case.** bd's `--title-contains` ignores case. Proposal: `matches` with `using: "substring"` is case-insensitive for counting and querying alike; the other choice is a case option on `matches`, which is a Core change.

### `addComment` (replaces asbuilt `addComment` and `issue/comment`)

Adds a comment to a resource. Ruled 2026-12-11: the target is a resource, not an issue. In `bd serve`'s CI every resource is an issue, so it works there as is. On arbitrary resources it needs the Comment/Annotation types, which is a second pass on Shelly's side.

```lumen
---: Add a comment to a resource.
---extern.cli.name: "comment"
---extern.cli.aliases: [ "comments add" ]
---bdp.path: stdlib/addComment
operation addComment(
    ---: The resource to comment on.
    ---extern.cli.positional: 0
    target: ref<any>,

    ---: The comment text. bd reads it from the rest of the line, from `--file`, or from `--stdin`.
    ---extern.cli.positional: 1
    ---extern.cli.source: { file: "file", stdin: true }
    body: text
  )
  ---: The new comment.
  -> rep<Comment>
```

- **No `author` parameter.** The author comes from the request's provenance, as `issue/comment` already says. asbuilt took an `author`; `bd comments add --author` is the only command that sets it, and over BDP it is refused until Donna says otherwise.
- **The name was `addComment`; it is now `stdlib/comment`,** by the naming rule (the path's last segment is the name).
- **`bd comment` and `bd comments add` are one operation.** `comments add` becomes an alias. Their flag spellings differ today (`-f` and `--author` on one, `--stdin` on the other); the projection gives both the union.

<!-- generated by scripts/stage2-audit/gen_asdesired.py: begin -->

## Compound commands

32 commands make two or more asbuilt calls in at least one run.

### `bd assign`

- **Asbuilt ops called:** `getIssue`, `updateIssue`
- **Pattern:** A
- **Successor:** `patch`
- **Calls today:**
  - `getIssue` → `updateIssue`

### `bd children`

- **Asbuilt ops called:** `listSettings`, `listIssues`
- **Pattern:** B ×2
- **Successor:** `stdlib/listResources`
- **Calls today:**
  - `listSettings` → `listIssues` ×2

### `bd close`

- **Asbuilt ops called:** `getIssue`, `batchCloseIssues`, `closeIssue`
- **Pattern:** A ×8
- **Successor:** `stdlib/batch`, `issue/close`
- **Calls today:**
  - `getIssue` → `batchCloseIssues` ×5
  - `getIssue` → `getIssue` → `batchCloseIssues` ×2
  - `getIssue` → `closeIssue` (exited 13)

### `bd comment`

- **Asbuilt ops called:** `getIssue`, `addComment`
- **Pattern:** A
- **Successor:** `issue/comment`
- **Calls today:**
  - `getIssue` → `addComment`

### `bd comments`

- **Asbuilt ops called:** `getIssue`
- **Pattern:** fan-out ×2
- **Successor:** `show`
- **Calls today:**
  - `getIssue` → `getIssue` ×2

### `bd comments add`

- **Asbuilt ops called:** `getIssue`, `addComment`
- **Pattern:** A
- **Successor:** `issue/comment`
- **Calls today:**
  - `getIssue` → `addComment`

### `bd create`

- **Asbuilt ops called:** `getSetting`, `getIssue`, `createIssue`, `listSettings`, `applyBatch`
- **Pattern:** B ×5, A+B ×3, A
- **Successor:** `create`, `stdlib/batch`
- **Calls today:**
  - `getSetting` → `getSetting` → `createIssue` ×5
  - `getSetting` → `getSetting` → `getIssue` → `createIssue`
  - `getIssue` → `createIssue`
  - `listSettings` → `getSetting` → `getSetting` → `getIssue` → `getIssue` → `getIssue` → `applyBatch`
  - `listSettings` → `getSetting` → `getSetting` → `getIssue` → `getIssue` → `applyBatch`
  - `createIssue`
  - (no call) (exited 1)

### `bd delete`

- **Asbuilt ops called:** `getIssue`, `deleteIssues`
- **Pattern:** A ×6
- **Successor:** `stdlib/deleteMany`
- **Calls today:**
  - `getIssue` → `deleteIssues` ×3
  - `getIssue` → `getIssue` → `deleteIssues` ×2
  - `getIssue` → `deleteIssues` (exited 13)

### `bd dep add`

- **Asbuilt ops called:** `getIssue`, `addDependencies`, `listDependencyCycles`
- **Pattern:** workflow ×2
- **Successor:** `issue/dep/add`, `issue/dep/cycles`
- **Calls today:**
  - `getIssue` → `getIssue` → `addDependencies` → `listDependencyCycles` ×2

### `bd dep list`

- **Asbuilt ops called:** `getIssue`, `listRelatedIssues`, `listDependencies`
- **Pattern:** workflow, A
- **Successor:** `stdlib/graph`, `issue/dep/list`
- **Calls today:**
  - `getIssue` → `listRelatedIssues` → `listDependencies`
  - `getIssue` → `listRelatedIssues`
  - `listDependencies`

### `bd dep remove`

- **Asbuilt ops called:** `getIssue`, `listDependencies`, `removeDependency`
- **Pattern:** workflow ×2
- **Successor:** `issue/dep/list`, `issue/dep/remove`
- **Calls today:**
  - `getIssue` → `listDependencies` → `removeDependency` → `getIssue` → `getIssue`
  - `getIssue` → `listDependencies` → `removeDependency`

### `bd dep tree`

- **Asbuilt ops called:** `getIssue`, `getDependencyTree`
- **Pattern:** A ×2
- **Successor:** `issue/dep/tree`
- **Calls today:**
  - `getIssue` → `getDependencyTree` ×2

### `bd export`

- **Asbuilt ops called:** `listIssues`, `listDependencies`, `getIssue`, `getSetting`, `listMemories`
- **Pattern:** workflow ×2
- **Successor:** `stdlib/listResources`, `issue/dep/list`, `memory/memories`
- **Calls today:**
  - `listIssues` → `listDependencies` → `getIssue` → `getSetting` → `getSetting` → `listMemories`
  - `listIssues` → `listDependencies` → `listDependencies` → `getIssue` → `getIssue` → `getIssue` → `getIssue` → `getIssue` → `getSetting` → `getSetting`

### `bd gate add-waiter`

- **Asbuilt ops called:** `getIssue`, `updateIssue`
- **Pattern:** A
- **Successor:** `patch`
- **Calls today:**
  - `getIssue` → `updateIssue`

### `bd gate check`

- **Asbuilt ops called:** `queryIssues`, `closeIssue`
- **Pattern:** workflow
- **Successor:** `stdlib/query`, `issue/close`
- **Calls today:**
  - `queryIssues` ×3
  - `queryIssues` → `closeIssue` → `closeIssue`

### `bd gate create`

- **Asbuilt ops called:** `getIssue`, `createIssue`
- **Pattern:** A
- **Successor:** `create`
- **Calls today:**
  - `getIssue` → `createIssue`

### `bd graph`

- **Asbuilt ops called:** `getIssue`, `listDependencies`
- **Pattern:** A
- **Successor:** `issue/dep/list`
- **Calls today:**
  - `getIssue` → `listDependencies`

### `bd heartbeat`

- **Asbuilt ops called:** `getIssue`, `heartbeatIssue`
- **Pattern:** A ×5
- **Successor:** `issue/heartbeat`
- **Calls today:**
  - `getIssue` → `heartbeatIssue` (exited 1) ×3
  - `getIssue` → `heartbeatIssue` ×2

### `bd label add`

- **Asbuilt ops called:** `getIssue`, `updateIssue`
- **Pattern:** A ×2
- **Successor:** `patch`
- **Calls today:**
  - `getIssue` → `updateIssue` ×2

### `bd label remove`

- **Asbuilt ops called:** `getIssue`, `updateIssue`
- **Pattern:** A
- **Successor:** `patch`
- **Calls today:**
  - `getIssue` → `updateIssue`

### `bd list`

- **Asbuilt ops called:** `listSettings`, `listIssues`, `listDependencies`
- **Pattern:** B ×26, workflow ×2
- **Successor:** `stdlib/listResources`, `issue/dep/list`
- **Calls today:**
  - `listSettings` → `listIssues` ×26
  - `listSettings` → `listIssues` → `listDependencies` ×2

### `bd mol burn`

- **Asbuilt ops called:** `getIssue`, `listDependencies`, `deleteIssues`, `getSetting`
- **Pattern:** workflow ×2
- **Successor:** `issue/dep/list`, `stdlib/deleteMany`
- **Calls today:**
  - `getIssue` → `getIssue` → `getIssue` → `getIssue` → `listDependencies` → `listDependencies` → `deleteIssues`
  - `getIssue` → `getSetting` → `getSetting` (exited 1)

### `bd mol current`

- **Asbuilt ops called:** `listIssues`, `listDependencies`, `batchGetIssues`, `listRelatedIssues`, `getIssue`
- **Pattern:** workflow ×3
- **Successor:** `stdlib/listResources`, `issue/dep/list`, `stdlib/showMany`, `stdlib/graph`
- **Calls today:**
  - `listIssues` → `listDependencies` → `listDependencies` → `batchGetIssues` → `batchGetIssues` → `listRelatedIssues` → `listRelatedIssues` → `listRelatedIssues` → `listDependencies` → `batchGetIssues` → `listRelatedIssues` → `listRelatedIssues` → `listRelatedIssues` → `listRelatedIssues` → `listDependencies` ×2
  - `getIssue` → `batchGetIssues` → `listRelatedIssues` → `listRelatedIssues` → `listRelatedIssues` → `listRelatedIssues` → `listDependencies`

### `bd mol distill`

- **Asbuilt ops called:** `getIssue`, `listDependencies`
- **Pattern:** workflow
- **Successor:** `issue/dep/list`
- **Calls today:**
  - `getIssue` → `getIssue` → `getIssue` → `getIssue` → `getIssue` → `getIssue` → `listDependencies` → `listDependencies` → `listDependencies`

### `bd mol progress`

- **Asbuilt ops called:** `getIssue`, `batchGetIssues`, `listRelatedIssues`
- **Pattern:** workflow
- **Successor:** `stdlib/showMany`, `stdlib/graph`
- **Calls today:**
  - `getIssue` → `batchGetIssues` → `listRelatedIssues`

### `bd mol squash`

- **Asbuilt ops called:** `getIssue`, `listDependencies`, `deleteIssues`, `createIssue`, `closeIssue`, `updateIssue`
- **Pattern:** workflow ×2
- **Successor:** `issue/dep/list`, `stdlib/deleteMany`, `create`, `issue/close`, `patch`
- **Calls today:**
  - `getIssue` → `getIssue` → `getIssue` → `getIssue` → `getIssue` → `getIssue` → `listDependencies` → `listDependencies` → `listDependencies` → `deleteIssues` → `createIssue` → `closeIssue` → `deleteIssues` → `closeIssue` → `updateIssue`
  - `getIssue` → `getIssue` → `getIssue` → `getIssue` → `listDependencies` → `listDependencies` → `deleteIssues` → `createIssue` → `closeIssue` → `deleteIssues` → `closeIssue` → `updateIssue`

### `bd promote`

- **Asbuilt ops called:** `getIssue`, `updateIssue`, `addComment`
- **Pattern:** workflow
- **Successor:** `patch`, `issue/comment`
- **Calls today:**
  - `getIssue` → `updateIssue` → `addComment`

### `bd ready`

- **Asbuilt ops called:** `listReadyWork`, `getIssue`, `batchGetIssues`, `listRelatedIssues`, `listDependencies`, `claimNextIssue`
- **Pattern:** workflow
- **Successor:** `issue/ready`, `stdlib/showMany`, `stdlib/graph`, `issue/dep/list`, `issue/claim-next`
- **Calls today:**
  - `listReadyWork` ×11
  - `getIssue` → `batchGetIssues` → `listRelatedIssues` → `listRelatedIssues` → `listRelatedIssues` → `listRelatedIssues` → `listDependencies`
  - `claimNextIssue`

### `bd reopen`

- **Asbuilt ops called:** `getIssue`, `reopenIssue`
- **Pattern:** A ×2
- **Successor:** `issue/reopen`
- **Calls today:**
  - `getIssue` → `reopenIssue` ×2

### `bd set-state`

- **Asbuilt ops called:** `getIssue`, `createIssue`, `updateIssue`
- **Pattern:** workflow
- **Successor:** `create`, `patch`
- **Calls today:**
  - `getIssue` → `createIssue` → `updateIssue`

### `bd show`

- **Asbuilt ops called:** `getIssue`, `queryIssues`
- **Pattern:** fan-out ×3, workflow
- **Successor:** `stdlib/query`
- **Calls today:**
  - `getIssue` ×4
  - `getIssue` → `getIssue` → `getIssue` → `getIssue`
  - `queryIssues` → `getIssue`
  - `getIssue` (exited 1)
  - `getIssue` → `getIssue` → `getIssue`
  - `getIssue` → `getIssue`

### `bd update`

- **Asbuilt ops called:** `getIssue`, `updateIssue`
- **Pattern:** A ×29, workflow
- **Successor:** `patch`
- **Calls today:**
  - `getIssue` → `updateIssue` ×23
  - `getIssue` → `updateIssue` (exited 13) ×4
  - `getIssue` → `updateIssue` (exited 1) ×2
  - `getIssue` → `updateIssue` → `getIssue` → `updateIssue`

## 1:1 commands

25 commands make exactly one asbuilt call.

| command | asbuilt op | successor | runs |
|---|---|---|---|
| `bd blocked` | `listBlockedIssues`, `listBlockingAnnotations` | `issue/blocked`, `issue/blocking-annotations` | 6 |
| `bd config get` | `getSetting` | `ops/config/get` | 2 |
| `bd config list` | `listSettings` | `ops/config/list` | 1 |
| `bd config set` | `setSetting` | `ops/config/set` | 1 |
| `bd config unset` | `unsetSetting` | `ops/config/unset` | 1 |
| `bd count` | `countIssues` | `stdlib/count` | 3 |
| `bd defer` | `getIssue` | `show` | 1 |
| `bd dep cycles` | `listDependencyCycles` | `issue/dep/cycles` | 1 |
| `bd forget` | `forgetMemory` | `memory/forget` | 1 |
| `bd gate list` | `queryIssues` | `stdlib/query` | 2 |
| `bd history` | `getIssue` | `show` | 1 (a run exited nonzero; its sequence may be cut short) |
| `bd label list` | `getIssue` | `show` | 1 |
| `bd memories` | `listMemories` | `memory/memories` | 1 |
| `bd prime` | `listMemories` | `memory/memories` | 1 |
| `bd purge` | `sweepIssues` | `issue/sweepIssues` | 2 |
| `bd query` | `queryIssues` | `stdlib/query` | 6 |
| `bd recall` | `getMemory` | `memory/recall` | 1 |
| `bd reclaim` | `reclaimIssues` | `issue/reclaim` | 2 |
| `bd remember` | `rememberMemory` | `memory/remember` | 1 |
| `bd search` | `listIssues` | `stdlib/listResources` | 2 |
| `bd state` | `getIssue` | `show` | 1 |
| `bd status` | `getStats` | `issue/stats` | 3 |
| `bd types` | `listSettings` | `ops/config/list` | 1 |
| `bd unclaim` | `getIssue` | `show` | 1 (a run exited nonzero; its sequence may be cut short) |
| `bd undefer` | `getIssue` | `show` | 1 |

## Operations no command calls

10 asbuilt operations were called by no command in the replay. Some have no CLI caller (only `bd serve` uses them); for others, no probe reached them.

| asbuilt op | successor |
|---|---|
| `advanceMolecule` | `issue/advance` |
| `batchCreateIssues` | `stdlib/batch` |
| `claimIssue` | `issue/update` |
| `compareAndSetMetadata` | `issue/metadata/compare-and-set` |
| `countDependencyEdges` | `issue/dep/count` |
| `countReadyWork` | `issue/ready-count` |
| `health` | `ops/health` |
| `listEvents` | none yet |
| `releaseIssue` | `issue/unclaim` |
| `watchEvents` | none yet |

## Local commands

14 commands made no asbuilt call in the replay: they work locally, or refused before calling.

`bd backup status`, `bd context`, `bd duplicates`, `bd epic status`, `bd events tail`, `bd find-duplicates`, `bd import`, `bd lint`, `bd orphans`, `bd ping`, `bd recompute-blocked`, `bd sql`, `bd stale`, `bd version`

<!-- generated: end -->

## Additional native operations

#### memory/listValues

```lumen!
---: "Experimental memories"
---extern.cli.name: "memories"
readonly operation memory.listValues(
  ---: "search"
  ---extern.cli.positional: 0
  search?: text
)
  -> [ DemoMemory ]
```

#### memory/store

```lumen!
---: "Experimental remember"
---extern.cli.name: "remember"
operation memory.store(
  ---: "body"
  ---extern.cli.positional: 0
  body: text,
  ---: "key"
  key: text
)
  -> DemoStoredMemory
```

#### issue/stateList

```lumen!
---: "Experimental state list"
---extern.cli.name: "state list"
readonly operation issue.stateList(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>
)
  -> [ text ]
```

#### issue/statuses

```lumen!
---: "Experimental statuses"
---extern.cli.name: "statuses"
readonly operation issue.statuses(

)
  -> [ DemoStatus ]
```

#### issue/gate/open

```lumen!
---: "Experimental gate list"
---extern.cli.name: "gate list"
readonly operation issue.gate.open(
  ---: "all"
  all?: bool,
  ---: "limit"
  limit?: integer
)
  -> [ DemoGate ]
```

#### issue/gate/inspect

```lumen!
---: "Experimental gate check"
---extern.cli.name: "gate check"
readonly operation issue.gate.inspect(
  ---: "limit"
  limit?: integer
)
  -> [ DemoGate ]
```

#### issue/gate/pending

```lumen!
---: "Experimental gate discover"
---extern.cli.name: "gate discover"
readonly operation issue.gate.pending(

)
  -> [ DemoGate ]
```

#### issue/gate/show

```lumen!
---: "Experimental gate show"
---extern.cli.name: "gate show"
readonly operation issue.gate.show(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>
)
  -> DemoGate
```

#### issue/gate/wait

```lumen!
---: "Experimental gate add-waiter"
---extern.cli.name: "gate add-waiter"
operation issue.gate.wait(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "waiter"
  ---extern.cli.positional: 1
  waiter: text
)
  -> bool
```

#### issue/gate/resolve

```lumen!
---: "Experimental gate resolve"
---extern.cli.name: "gate resolve"
operation issue.gate.resolve(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "reason"
  reason?: string
)
  -> bool
```

#### issue/gate/createHuman

```lumen!
---: "Experimental gate create"
---extern.cli.name: "gate create"
operation issue.gate.createHuman(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "title"
  title: text,
  ---: "creator"
  creator: text,
  ---: "owner"
  owner: string,
  ---: "gateType"
  gateType?: string,
  ---: "awaitID"
  awaitID?: string,
  ---: "reason"
  reason?: string,
  ---: "timeout"
  timeout?: integer,
  ---: "repo"
  repo?: string
)
  -> DemoGate
```

#### issue/show

```lumen!
---: "Show resources."
---extern.cli.aliases: ["/view"]
---extern.cli.name: "show"
readonly operation issue.show(
  ---: "Where to look."
  scope: Scope,
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "includeDependents"
  includeDependents?: bool,
  ---: "includeComments"
  includeComments?: bool,
  ---: "briefDeps"
  briefDeps?: bool,
  ---: "thread"
  thread?: bool,
  ---: "relations"
  relations?: bool
)
  -> DesiredDetails | DesiredThread | [ DesiredRelated ]
```

#### issue/readyRead

```lumen!
---: "Show ready work (open, no active blockers)."
---extern.cli.name: "ready"
readonly operation issue.readyRead(
  ---: "limit"
  limit?: integer,
  ---: "mol"
  mol?: ref<Molecule>,
  ---: "options"
  options?: DesiredReadyRequest,
  ---: "decorate"
  decorate?: bool,
  ---: "explain"
  explain?: bool,
  ---: "gated"
  gated?: bool
)
  -> [ DesiredIssueRow ] | DesiredMoleculeReady | DesiredListPage | DesiredReadyExplanation | [ DesiredGatedRow ]
```

#### issue/mol/show

```lumen!
---: "Read the molecule graph."
---extern.cli.name: "mol show"
readonly operation issue.mol.show(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>
)
  -> DesiredGraph
```

#### issue/orphansRead

```lumen!
---: "Read orphan candidates for comparison with local Git history."
---extern.cli.name: "orphans"
readonly operation issue.orphansRead(
  ---: "labels"
  labels?: [ string ],
  ---: "labelsAny"
  labelsAny?: [ string ]
)
  -> DesiredOrphanCandidates
```

#### issue/mol/distillGraph

```lumen!
---: "Read the graph for a named local formula."
---extern.cli.name: "mol distill"
readonly operation issue.mol.distillGraph(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "Local formula name."
  ---extern.cli.positional: 1
  name: string
)
  -> DesiredDistillation
```

#### issue/updateOne

```lumen!
---: "Update one or more issues; the update `issue/Issue` registers."
---extern.cli.name: "update"
operation issue.updateOne(
  ---: "The id."
  ---extern.cli.positional: 0
  refs: [ ref<any> ],
  ---: "Claim each issue for the caller, in the same write as the other changes (`bd update --claim`)."
  claim?: bool,
  ---: "Priority (0-4 or P0-P4, 0=highest)."
  ---extern.cli.short: "p"
  priority?: Priority,
  ---: "Fields to set, including explicit clears."
  changes?: DemoIssueChanges,
  ---: "Apply force to the selected update and claim policies."
  force?: bool,
  ---: "Require a matching ifRevision value."
  ifRevision?: string,
  ---: "Require a matching ifAssignee value."
  ifAssignee?: string,
  ---: "Require a matching ifStatus value."
  ifStatus?: string
)
  -> [ DemoWriteIssue ]
```

#### issue/createOne

```lumen!
---: "Create an issue (or several, from a markdown file); the create `issue/Issue` registers."
---extern.cli.name: "create"
operation issue.createOne(
  ---: "The id to give the new issue; absent, the service mints one."
  ---extern.cli.flag: "id"
  requestedId?: RequestedId,
  ---: "The title."
  ---extern.cli.positional: 0
  ---extern.cli.flag: "title"
  title?: string,
  ---: "Parent issue ID for hierarchical child (e.g., 'bd-a3f8e9')."
  parent?: ref<Issue>,
  ---: "Priority (0-4 or P0-P4, 0=highest)."
  ---extern.cli.short: "p"
  ---extern.cli.default: 2
  priority?: Priority,
  ---: "Owner for new issues."
  owner?: string,
  ---: "Issue type."
  type?: string,
  ---: "Initial issue fields."
  initial?: DemoCreateFields,
  ---: "Dependency edges to create atomically."
  dependencies?: DemoCreateDependencies,
  ---: "Spawner gate."
  waitsFor?: DemoWaitsFor,
  ---: "Do not inherit labels from the parent."
  noInheritLabels?: bool,
  ---: "Allow explicit IDs outside the workspace prefix."
  force?: bool,
  ---: "Preview creation without inserting a row."
  dryRun?: bool
)
  -> DemoWriteIssue
```

#### issue/createGraph

```lumen!
---: "Create resources and the relationships between them as one act: `bd create --graph`. Owned by the batch design."
---extern.cli.name: "create"
operation issue.createGraph(
  ---: "Graph plan with local parent references."
  plan: DemoWriteGraphPlan,
  ---: "Owner for new issues."
  owner?: string,
  ---: "Allow explicit IDs outside the workspace prefix."
  force?: bool,
  ---: "Create ephemeral graph nodes."
  ephemeral?: bool,
  ---: "Create graph nodes without history."
  noHistory?: bool
)
  -> DemoWriteGraphResult
```

#### issue/deleteOne

```lumen!
---: "Delete one or more resources."
---extern.cli.name: "delete"
operation issue.deleteOne(
  ---: "The resources to retire, from the positional arguments."
  ---extern.cli.positional: 0
  ---extern.cli.source: {"file": "from-file"}
  refs: [ unpinned<any> ],
  ---: "Compute the outcome without committing anything."
  ---extern.cli.default: true
  dryRun?: bool,
  ---: "Confirm deletion even if the target has dependents."
  force?: bool,
  ---: "Require this exact decimal revision token."
  ifRevision?: string,
  ---: "Also delete parent-child descendants."
  cascade?: bool,
  ---: "Read titles and related issues for a human preview."
  previewDetails?: bool
)
  -> DemoWriteDeleteReport
```

#### issue/todo/done

```lumen!
---: "Close one task."
---extern.cli.name: "todo done"
operation issue.todo.done(
  ---: "The issue to close."
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "The reason for closing."
  ---extern.cli.short: "r"
  reason?: text
)
  -> DemoWriteIssue
```

#### issue/human/dismiss

```lumen!
---: "Dismiss a human request."
---extern.cli.name: "human dismiss"
operation issue.human.dismiss(
  ---: "The issue to close."
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "The reason for closing."
  ---extern.cli.short: "r"
  reason?: text
)
  -> DemoWriteIssue
```

#### issue/purgePreview

```lumen!
---: "Preview purge with no mutations."
---extern.cli.name: "purge"
readonly operation issue.purgePreview(
  ---: "Only purge beads matching ID glob pattern (e.g., *-wisp-*)."
  pattern?: string,
  ---: "Request a preview only."
  dryRun: bool,
  ---: "Age threshold after close in nanoseconds."
  ageNanos?: integer,
  ---: "Retire deleted identifiers permanently."
  retainIds?: bool,
  ---: "Include no-history issues on the wisp plane."
  wispsPlane?: bool,
  ---: "Maximum number of issues to sweep."
  limit?: integer
)
  -> DemoSweepPreview
```

#### issue/prunePreview

```lumen!
---: "Preview prune with no mutations."
---extern.cli.name: "prune"
readonly operation issue.prunePreview(
  ---: "Only purge beads matching ID glob pattern (e.g., *-wisp-*)."
  pattern?: string,
  ---: "Request a preview only."
  dryRun: bool,
  ---: "Age threshold after close in nanoseconds."
  ageNanos?: integer,
  ---: "Retire deleted identifiers permanently."
  retainIds?: bool,
  ---: "Allow pruning issues referenced in live text."
  ignoreReferences?: bool
)
  -> DemoSweepPreview
```

#### issue/blockedMaintenance

```lumen!
---: "Describe how this workspace maintains blocking state."
---extern.cli.name: "recompute-blocked"
readonly operation issue.blockedMaintenance(

)
  -> DemoBlockedMaintenance
```

#### issue/gate/record

```lumen!
---: "Record a workflow run ID or a local bead sighting"
---extern.cli.name: "gate record"
operation issue.gate.record(
  ---: "ref"
  ---extern.cli.positional: 0
  ref: ref<Issue>,
  ---: "awaitID"
  awaitID?: string,
  ---: "seen"
  seen?: string
)
  -> bool
```

#### issue/claimNext

```lumen!
---: "Atomically claim the first matching ready issue."
operation issue.claimNext(
  ---: "Ready filters without paging."
  options: DesiredReadyRequest
)
  -> [ DesiredIssueRow ]
```

#### issue/countFiltered

```lumen!
---: "countFiltered"
readonly operation issue.countFiltered(
  ---: "filter"
  filter: DesiredCountFilter,
  ---: "bucket"
  bucket?: text
)
  -> DesiredCountResult
```

#### issue/summary

```lumen!
---: "summary"
readonly operation issue.summary(
  ---: "assignee"
  assignee?: text,
  ---: "skipBlocked"
  skipBlocked?: bool
)
  -> DesiredSummary
```

#### issue/createBatch

```lumen!
---: "Create markdown issues atomically."
---extern.cli.name: "create"
operation issue.createBatch(
  ---: "Issues and dependencies."
  items: [ DemoBatchIssue ],
  ---: "Version history message."
  provenance?: string,
  ---: "Owner for created issues."
  owner?: string,
  ---: "Allow explicit IDs outside the workspace prefix."
  force?: bool
)
  -> [ DemoWriteIssue ]
```

#### issue/mol/storeTemplate

```lumen!
---: "Store a new template with its steps and dependencies in one transaction"
---extern.cli.name: "cook"
operation issue.mol.storeTemplate(
  ---: "Template rows, root first"
  templates: [ DesiredTemplate ],
  ---: "Dependencies within this template"
  edges: [ DesiredTemplateEdge ]
)
  -> [ string ]
```

#### issue/pruneSweep

```lumen!
---: "Apply an explicitly confirmed prune."
---extern.cli.name: "prune"
operation issue.pruneSweep(
  ---: "Only purge beads matching ID glob pattern (e.g., *-wisp-*)."
  pattern?: string,
  ---: "Request a preview only."
  dryRun: bool,
  ---: "Age threshold after close in nanoseconds."
  ageNanos?: integer,
  ---: "Retire deleted identifiers permanently."
  retainIds?: bool,
  ---: "Allow pruning issues referenced in live text."
  ignoreReferences?: bool,
  ---: "Confirm irreversible deletion."
  force: bool
)
  -> DemoSweepApplied
```

#### issue/purgeSweep

```lumen!
---: "Apply an explicitly confirmed purge."
---extern.cli.name: "purge"
operation issue.purgeSweep(
  ---: "Only purge beads matching ID glob pattern (e.g., *-wisp-*)."
  pattern?: string,
  ---: "Request a preview only."
  dryRun: bool,
  ---: "Age threshold after close in nanoseconds."
  ageNanos?: integer,
  ---: "Retire deleted identifiers permanently."
  retainIds?: bool,
  ---: "Include no-history issues on the wisp plane."
  wispsPlane?: bool,
  ---: "Maximum number of issues to sweep."
  limit?: integer,
  ---: "Confirm irreversible deletion."
  force: bool
)
  -> DemoSweepApplied
```

#### issue/dep/assertEdges

```lumen!
---: "Add typed dependencies in one transaction"
---extern.cli.name: "dep add"
operation issue.dep.assertEdges(
  ---: "edges"
  edges: [ DesiredDepEdge ],
  ---: "skipPerEdgeCheck"
  skipPerEdgeCheck: bool,
  ---: "reportCycles"
  reportCycles: bool
)
  -> DesiredDepResult
```

#### issue/label/removePrefix

```lumen!
---: "Remove labels matching a prefix"
operation issue.label.removePrefix(
  ---: "ref"
  ref: ref<any>,
  ---: "prefix"
  prefix: text
)
  -> DesiredPrefixResult
```

#### issue/mol/active

```lumen!
---: "Read the active molecule graphs assigned to an agent."
readonly operation issue.mol.active(
  ---: "Agent name."
  agent: string
)
  -> [ DesiredGraph ]
```

## Native request and result types

```lumen!
---jsonschema: { minimum: 0 }
type DesiredNonnegative is integer
```

```lumen!
type DemoMemory = {
  key: string,
  value: string
}
```

```lumen!
type DemoStoredMemory = {
  key: string,
  value: string,
  replaced: bool
}
```

```lumen!
type DemoStatus = {
  name: string,
  category: string
}
```

```lumen!
type DemoGate = {
  id: string,
  issue_type: "gate",
  ...: any
}
```

```lumen!
type DesiredIssueRow = {
  id: string,
  title: string,
  status: string,
  dependency_count: integer,
  dependent_count: integer,
  ...: any
}
```

```lumen!
type DesiredDetails = {
  id: string,
  title: string,
  status: string,
  ...: any
}
```

```lumen!
type DesiredBlocked = {
  id: string,
  title: string,
  status: string,
  blocked_by_count: integer,
  ...: any
}
```

```lumen!
type DesiredRelated = {
  id: string,
  title: string,
  status: string,
  dependency_type: string,
  ...: any
}
```

```lumen!
type DesiredTreeNode = {
  id: string,
  title: string,
  status: string,
  depth: integer,
  truncated: bool,
  parent_id: string,
  ...: any
}
```

```lumen!
type DesiredCycle = {
  members: [ any ],
  partial: bool,
  ...: any
}
```

```lumen!
type DesiredMoleculeReady = {
  molecule_id: string,
  molecule_title: string,
  total_steps: integer,
  ready_steps: integer,
  ...: any
}
```

```lumen!
type DesiredGraph = {
  root: DesiredDetails,
  issues: [ DesiredDetails ],
  dependencies: [ {
  issue_id: string,
  depends_on_id: string,
  ...: any
} ] | null,
  ...: any
}
```

```lumen!
type DesiredOrphanCandidates = {
  prefix: string,
  candidates: [ DesiredDetails ],
  ...: any
}
```

```lumen!
type DesiredExport = {
  rows: [ {
  Issue: DesiredDetails,
  DependencyCount: integer,
  DependentCount: integer,
  CommentCount: integer,
  ...: any
} ],
  settings: {
  ...: any
},
  ...: any
}
```

```lumen!
type DesiredBurn = {
  deleted_count: integer,
  deleted_ids: [ string ],
  ...: any
}
```

```lumen!
type DesiredSquash = {
  molecule_id: string,
  squashed_count: integer,
  digest_id: string,
  deleted_count: integer,
  kept_children: bool,
  ...: any
}
```

```lumen!
type DesiredDistillation = {
  name: string,
  graph: DesiredGraph,
  ...: any
}
```

```lumen!
type DemoWriteIssue = {
  id: string,
  title: string,
  priority: integer,
  status: string,
  issue_type: string,
  created_at: string,
  updated_at: string,
  ...: any
}
```

```lumen!
type DemoReclaimedLease = {
  id: string,
  previous_owner: string,
  revision: string,
  ...: any
}
```

```lumen!
type DemoWriteGraphPlan = {
  nodes: [ {
  key: string,
  title: string,
  id?: string,
  type?: string,
  description?: string,
  assignee?: string,
  parent_key?: string,
  parent_id?: string,
  owner?: string,
  priority?: Priority,
  labels?: [ string ]
} ]
}
```

```lumen!
type DemoWriteGraphResult = {
  ids: {
  ...: string
},
  ...: any
}
```

```lumen!
type DemoWriteDeleteResult = {
  deleted: integer,
  dependencies: integer,
  events: integer,
  labels: integer,
  referencesUpdated: integer,
  dryRun: bool,
  deletedIDs: [ string ],
  orphaned: [ string ] | null,
  ...: any
}
```

```lumen!
type DemoSweepPreview = {
  DryRun: bool,
  Swept: integer,
  Dependencies: integer,
  Labels: integer,
  Events: integer,
  Skipped: {
  Pinned: integer,
  Referenced: integer,
  LiveDependent: integer,
  NotClosed: integer,
  UnknownClosedAt: integer,
  ClosedAtOrAfterCutoff: integer,
  Unreadable: integer,
  RetentionRequired: integer,
  ...: any
},
  Remaining: integer,
  RetainIDs: bool,
  ReferencedIDs: [ string ] | null,
  ...: any
}
```

```lumen!
type DemoBlockedMaintenance = {
  maintainedBy: "server",
  ...: any
}
```

```lumen!
type DesiredListRequest = {
  Status?: string,
  ExcludeStatus?: [ string ] | null,
  IssueType?: string,
  Assignee?: string,
  TitleSearch?: string,
  SpecPrefix?: string,
  IDFilter?: string,
  Query?: string,
  Labels?: [ string ] | null,
  LabelsAny?: [ string ] | null,
  ExcludeLabels?: [ string ] | null,
  LabelPattern?: string,
  LabelRegex?: string,
  TitleContains?: string,
  DescContains?: string,
  NotesContains?: string,
  ExternalContains?: string,
  ExternalRef?: string,
  CreatedBefore?: string | null,
  CreatedAfter?: string | null,
  UpdatedAfter?: string | null,
  UpdatedBefore?: string | null,
  ClosedAfter?: string | null,
  ClosedBefore?: string | null,
  DeferAfter?: string | null,
  DeferBefore?: string | null,
  DueAfter?: string | null,
  DueBefore?: string | null,
  EmptyDesc?: bool,
  NoAssignee?: bool,
  NoLabels?: bool,
  SkipLabels?: bool,
  SkipCounts?: bool,
  IncludeComments?: bool,
  Brief?: bool,
  Priority?: integer | null,
  PriorityMin?: integer | null,
  PriorityMax?: integer | null,
  PinnedFlag?: bool,
  NoPinnedFlag?: bool,
  IncludeTemplates?: bool,
  IncludeGates?: bool,
  IncludeInfra?: bool,
  IncludeEphemeral?: bool,
  IncludeAllTypes?: bool,
  ExcludeTypes?: [ string ] | null,
  ParentID?: string,
  NoParent?: bool,
  MolType?: string | null,
  WispType?: string | null,
  DeferredFlag?: bool,
  OverdueFlag?: bool,
  MetadataFields?: {
  ...: string
} | null,
  HasMetadataKey?: string,
  AllFlag?: bool,
  ReadyFlag?: bool,
  SortBy?: string,
  Reverse?: bool,
  Limit?: integer | null,
  Offset?: integer,
  AfterCreatedAt?: string | null,
  AfterID?: string,
  AfterPriority?: integer | null,
  MaxRows?: integer,
  MaxRowsSource?: string
}
```

```lumen!
type DesiredQueryRequest = {
  Expression?: string,
  IncludeClosed?: bool,
  SortBy?: string,
  Reverse?: bool,
  Limit?: integer | null,
  Offset?: integer
}
```

```lumen!
type DesiredListPage = {
  items: [ DesiredIssueRow ],
  hasMore: bool,
  edges?: {
  ...: any
},
  targets?: [ any ],
  blocking?: {
  ...: any
},
  ...: any
}
```

```lumen!
type DemoIssueChanges = {
  title?: string,
  description?: string,
  design?: string,
  acceptance?: string,
  notes?: string,
  appendNotes?: string,
  specId?: string,
  awaitId?: string,
  closedBySession?: string,
  assignee?: string,
  parentId?: string,
  status?: string,
  type?: string,
  estimate?: DesiredNonnegative,
  externalRef?: string | null,
  dueAt?: string | null,
  deferUntil?: string | null,
  persistence?: "persistent" | "ephemeral" | "no_history",
  setLabels?: [ string ],
  mergeMetadata?: {
  ...: any
},
  setMetadata?: {
  ...: any
},
  addLabels?: [ string ],
  removeLabels?: [ string ],
  unsetMetadata?: [ string ]
}
```

```lumen!
type DesiredReadyRequest = {
  IssueType?: string,
  Assignee?: string,
  Unassigned?: bool,
  Labels?: [ string ] | null,
  LabelsAny?: [ string ] | null,
  ExcludeLabels?: [ string ] | null,
  LabelPattern?: string,
  LabelRegex?: string,
  Priority?: integer | null,
  ParentID?: string,
  MolType?: string | null,
  IncludeDeferred?: bool,
  IncludeEphemeral?: bool,
  ExcludeTypes?: [ string ] | null,
  MetadataFields?: {
  ...: string
} | null,
  HasMetadataKey?: string,
  Sort?: string,
  Limit?: integer | null,
  Offset?: integer,
  Brief?: bool
}
```

```lumen!
type DesiredBlockedRequest = {
  ParentID?: string,
  Labels?: [ string ] | null,
  LabelsAny?: [ string ] | null,
  ExcludeLabels?: [ string ] | null
}
```

```lumen!
type DesiredReadyExplanation = {
  ready: [ any ],
  blocked: [ any ],
  summary: {
  ...: any
},
  ...: any
}
```

```lumen!
type DesiredGatedRow = {
  molecule_id: string,
  molecule_title: string,
  closed_gate: DesiredDetails,
  ready_step: DesiredDetails,
  ...: any
}
```

```lumen!
type DesiredBlockedFlags = {
  ...: bool
}
```

```lumen!
type DesiredCountFilter = {
  ...: any
}
```

```lumen!
type DesiredCountResult = {
  ...: any
}
```

```lumen!
type DesiredSummary = {
  ...: any
}
```

```lumen!
type DemoCreateFields = {
  description?: string,
  design?: string,
  acceptance_criteria?: string,
  notes?: string,
  spec_id?: string,
  status?: string,
  assignee?: string,
  external_ref?: string,
  due_at?: string,
  defer_until?: string,
  storage_class?: string,
  mol_type?: string,
  wisp_type?: string,
  event_kind?: string,
  actor?: string,
  target?: string,
  payload?: string,
  ephemeral?: bool,
  no_history?: bool,
  estimated_minutes?: DesiredNonnegative,
  labels?: [ string ],
  metadata?: {
  ...: any
}
}
```

```lumen!
type DemoCreateDependencies = [ {
  TargetID: string,
  Type: string,
  Reverse?: bool,
  Metadata?: string,
  ThreadID?: string
} ]
```

```lumen!
type DemoWaitsFor = {
  SpawnerID: string,
  Gate?: string
}
```

```lumen!
type DemoBatchIssue = {
  title: string,
  type: string,
  priority?: Priority,
  initial: {
  description?: string,
  design?: string,
  acceptance_criteria?: string,
  notes?: string,
  spec_id?: string,
  status?: string,
  assignee?: string,
  external_ref?: string,
  due_at?: string,
  defer_until?: string,
  storage_class?: string,
  mol_type?: string,
  wisp_type?: string,
  event_kind?: string,
  actor?: string,
  target?: string,
  payload?: string,
  ephemeral?: bool,
  no_history?: bool,
  estimated_minutes?: DesiredNonnegative,
  labels?: [ string ],
  metadata?: {
  ...: any
}
},
  dependencies?: [ {
  TargetID: string,
  Type: string,
  Reverse?: bool,
  Metadata?: string,
  ThreadID?: string
} ]
}
```

```lumen!
type DesiredTemplate = {
  id: string,
  title: string,
  description?: string,
  notes?: string,
  status: string,
  issue_type: string,
  assignee?: string,
  created_at?: string,
  updated_at?: string,
  source_formula?: string,
  source_location?: string,
  await_type?: string,
  await_id?: string,
  priority: integer,
  metadata?: {
  ...: any
},
  labels?: [ string ],
  timeout?: integer,
  is_template: bool
}
```

```lumen!
type DesiredTemplateEdge = {
  issue_id: string,
  depends_on_id: string,
  type: string,
  metadata?: string,
  created_at?: string
}
```

```lumen!
type DesiredThread = {
  root: DesiredDetails,
  messages: [ DesiredDetails ],
  repliesTo: {
  ...: string
},
  ...: any
}
```

```lumen!
type DemoSweepApplied = {
  DryRun: bool,
  Swept: integer,
  Dependencies: integer,
  Labels: integer,
  Events: integer,
  Skipped: {
  Pinned: integer,
  Referenced: integer,
  LiveDependent: integer,
  NotClosed: integer,
  UnknownClosedAt: integer,
  ClosedAtOrAfterCutoff: integer,
  Unreadable: integer,
  RetentionRequired: integer,
  ...: any
},
  Remaining: integer,
  RetainIDs: bool,
  ReferencedIDs: [ string ] | null,
  ...: any
}
```

```lumen!
type DesiredDepEdge = {
  source: {
  id: string
},
  target: {
  id: string
},
  type: string
}
```

```lumen!
type DesiredDepResult = {
  added: [ {
  source: {
  id: string
},
  target: {
  id: string
},
  type: string,
  edge: {
  id: string
}
} ],
  cycles?: [ {
  ...: any
} ],
  warning?: string
}
```

```lumen!
type DesiredEdgeAnchor = {
  ID: string,
  Missing: bool,
  Edges: null | [ any ],
  ...: any
}
```

```lumen!
type DemoCloseFollowup = {
  closed: [ DemoWriteIssue ],
  unblocked?: [ DemoWriteIssue ],
  advance?: {
  ClosedStep: DemoWriteIssue,
  NextStep?: DemoWriteIssue | null,
  MoleculeID: string,
  Complete: bool,
  Claimed: bool,
  ...: any
},
  warning?: string
}
```

```lumen!
type DesiredPrefixResult = {
  ...: any
}
```

```lumen!
type DemoWriteDeleteReport = {
  deleted: integer,
  dependencies: integer,
  events: integer,
  labels: integer,
  referencesUpdated: integer,
  dryRun: bool,
  deletedIDs: [ string ],
  orphaned: [ string ] | null,
  titles?: {
  ...: string
},
  connected?: {
  ...: DemoWriteIssue
},
  incoming?: [ DemoWriteIssue ],
  edges?: [ {
  issue_id: string,
  depends_on_id: string,
  type: string,
  ...: any
} ],
  ...: any
}
```
