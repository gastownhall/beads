# BDP in beads

BDP, the Beads Protocol, is specified in
[gastownhall/bdp](https://github.com/gastownhall/bdp). `bd serve` and
`bd connect` are to gain it as a second, opt-in protocol behind
`--protocol bdp|both`, marked [EXPERIMENTAL]. `v0` stays the default, and
beads' own HTTP contract stays `/v0`, defined by
`internal/httpapi/spec/openapi.v0.yaml` and
[bd-serve-v0.md](bd-serve-v0.md).

**Support.** BDP in `bd serve` is experimental, and stays so for now
(2026-12-13). It is bd's own test server, for the served test tiers below and
for playtests, and carries no compatibility promise; bd serve says so when it
starts. `/v0` remains the supported contract. The bar for supporting BDP here
later is `/v0`'s quality and capability.

`bd serve --protocol bdp|both` answers BDP as one scope mounted at
`/v-bdp`, beside `/v0` (`internal/httpapi/bdp_serve.go`). The mount is not
`/bdp`, because BDP reserves its own first path segments `bdp` and `sys`
within a scope, and `/bdp/bdp/openapi` would stutter. It answers the floor
Core requires of every scope, discovery (`GET /v-bdp/`) and
`/sys/capabilities`, and advertises the Core primitives it serves over bd's
issues (below), sync `call` and `pull`. Every v0 operation
but the streaming `watchEvents` is callable as
`sys/packages/asbuilt/<operationId>` (`internal/httpapi/bdp_call.go`), the
member address `/sys/packages/<binding>/<name>` that stdlib.lumen gives a
package operation (gastownhall/bdp#727). The one other package member it
serves is the standard library's `reflect`, at
`sys/packages/stdlib/reflect` (`internal/httpapi/bdp_reflect.go`): it lists
itself and then every asbuilt operation, read from the same document in its
own order, in the shape bdp-rs gives the same package, so `bd asbuilt` and
`bd stdlib` build the same tree from either service. The call table is read from the
embedded v0 document, not written by hand, and each call runs as its v0 request
through that operation's route row, so it gets the row's own checks. A 2xx is
the Reply's `success`; a 409 whose code the operation declares
(`x-bd-codes`) is its `failure`; anything else is a `fault` at the closest
Core code by status, the table bdp-rs's `rust:v0` bridge uses, with the v0
problem in the Problem's `v0` member.

Change events are the scope's changefeed, `pull` on `/v-bdp/sys/changes/-/pull`
(`internal/httpapi/bdp_changes.go`), in place of `watchEvents`. It reads the
same events journal: the `page` transport runs the `listEvents` row and the
`sse` transport the `watchEvents` row (`jsonl` is not offered). Each journal
record is a ChangeEvent: `create` is `created`, `delete` is `deleted`, and
every other op is `updated` with the full post-image. The subject is the
issue, its revision and the event's ordinal are the record's `seq`, and the
record rides verbatim in a `v0` member, so bd's client (`WatchEvents` over
`--protocol bdp`) hands back exactly the records it gets over v0. The cursor is
the `seq` in decimal. A disabled journal is an absent channel (404), and a
checkpoint pruned past is `cursor-expired` (410), each with v0's problem in
`v0`. A bare `GET /v-bdp/sys/changes` is `get` of the channel's descriptor, the
intrinsic `rep<Channel>` Core reserves there: a `source` whose `pullSchema`
cites core's `ChangeEvent` by URL at the pinned commit (the `json-type` arm),
`broadcast`, with a `count` retention window of the workspace's
`events-journal-retain-rows` floor (a time window cannot be stated: Core's
`Retention` gives its amount no unit). It is absent (404) when the journal is
off, as `pull` is. The other readings match the descriptor bdp-rs serves for
its own changefeed, which states `forever` because its stores never trim.

**[EXPERIMENTAL] The catalog-driven call layer (OPS-1506).** bd serve
also serves the stdlib and issue operations of the generated Lumen package at their
own member addresses, `POST /v-bdp/sys/packages/<package>/<name>/-/call`
(`internal/httpapi/bdp_packages.go`). Edit `internal/httpapi/bdpcatalog/experimental/asdesired/asdesired.lumen.md`
and run `scripts/bdp-asdesired-vendor.sh BDP_CHECKOUT LUMEN_CHECKOUT`.
The script reads the exact Git revisions in the script, writes whole operation
members and a source type index, and records SHA-256 hashes in `PIN`.
The native schema bundle constrains the Go result shapes. Keep these constraints
in sync with the design when changing a type. This experiment leaves the
`third_party/bdp` protocol pin unchanged. Everything that is the same
for every operation is read from the catalog, never written per operation:
one mount per operation this build implements (`bdpServedOps`; a declared
but unimplemented one is Core's unrouted 404); each argument bound to a
declared parameter and checked against its type, the catalog's Lumen type
lowered to JSON Schema over the vendored bundles (`internal/httpapi/bdpcatalog`),
with an undeclared, repeated, missing or ill-typed argument a bare
`invalid-parameter` Problem before anything runs; and an implementation's
error mapped to a Core code (`bdpClassify`), bd's v0 problem riding in `v0`
where there is one. Type-owned writes (asdesired, "Type-owned writes") are
dispatched inside the service (`internal/httpapi/bdp_dispatch.go`):
`stdlib/create` runs its type's registered create, `stdlib/update` and
`stdlib/delete` group their refs by each ref's effective registration (the
type's own, else its nearest supertype's along its `refines` chain; type
paths are Core's kebab-case ones, `issue/task`, compared exactly), and a
registered operation hands a replacing subtype's ref on and answers `failed`
for a ref of another type. The registrations are data
(`bdpTypeRegistrations`: `issue/issue` registers `issue/create` and
`issue/update`) until the catalog exports type metadata. A refusal because
of the issue's state (a blocked close, a claimed issue, a template) is the
operation's own failure, not a 412: a single-target call answers 409 with a
`failure` Reply at bd's code kebab-cased (`not-closable`), and a per-ref
operation answers that ref `blocked` with the code as its `reason`. Points
neither Core nor asdesired settles are marked `OPEN(asdesired)` or
`OPEN(core)` in the code.

**[EXPERIMENTAL] Core's primitives over issues (OPS-1506).** bd serve hosts
bd's issues as Core resources (`internal/httpapi/bdp_core.go`,
`bdp_bulk.go`), and nothing else: dependencies stay reachable through the
operations, and a write naming any type but an issue type is
`invalid-parameter`. An issue's id is its bd id (`GET /v-bdp/bd-42`), its
type path `issue/<type>` (`issue/issue` with none), its body issue.lumen's
members read off bd's columns (`bdp_issue_rep.go`), and its plane its
`storageClass`. Each primitive is one call into bd's domain roles: `show`
is `BatchGetter.GetMany`; `enumerate` is one `Reader.List` in the keyset
order, its cursor the v0 list cursor and its channel
(`sys/enumerations/<selection>`) pulled from that cursor; `create` is
`Lifecycle.Create`; `put` and `patch` (a JSON Patch over the
representation, `bdp_jsonpatch.go`) are `Lifecycle.Update` under the row's
version, or a create when `put` finds no issue; `delete` is
`Deleter.Delete`; `export` is `issueops.ReadExport` as jsonl; and `import`
is one `Importer.ImportBatch`, offered when the server has the import role.
`enumerate`'s `where` and the `?precondition=` guard of `put`, `patch` and
`delete` share one Filter evaluator (`bdp_filter.go`), whose `is-a` follows
the type's `refines` chain and which pushes down to the query layer what it
can. The scope is `unversioned` and `reusable`, so no write takes `If-Match`,
`delete` of an absent id is the idempotent success, and `revisions` stays
`capability-not-supported` (405) on any `{id}/-/revisions`, as does Core's
older `/-/list`.

`bd bdp` is the client's command per BDP primitive, as `bdp-cli.md` (in
gastownhall/bdp) specifies them: each sends only its primitive, takes the
primitive's flags, prints the answer in `--output-mode json|raw|text`, and
exits by that document's §10 table: 0 ok, 3 the problem code
`capability-not-supported` at whatever status, 4 any other 4xx, 5 the rest (a
bare 501 included). A call's Outcome exits 0 for `success` and `canceled`, 4
for `failure`, and as its Problem for `fault`. Two functions map them,
`bdpProblemExit` and `bdpOutcomeExit` in `cmd/bd/bdp.go`, for every command
that reports a service's answer (`bd bdp`, `bd call`, `bd reflect`,
`bd asbuilt`, `bd stdlib`, `bd pull`, the routed commands). `bd bdp`
targets `--scope <url>` or else the workspace's BDP connection, so it works
against any BDP scope. `get`, `list`, `revisions`, `create`, `put`,
`update` (patch), `delete`, `call` and `pull` are here (`cmd/bd/bdp*.go`);
`scope`, `export`, `import`, `push` and `cancel` follow. A selector (`--include`, `--omit`,
`--expand`, `--select`) is sent as `select` when the scope advertises one on
`list`; otherwise bd projects `--include` and `--omit` itself and refuses
`--expand`.

On the client, a ref is written `ID` or `ID@REV`, and only
`wire.ParseRef` (`internal/httpclient/wire/bdp_ref.go`) reads one. It turns
the string into the `ResourceId` object (`{"id","rev"?}`) a BDP `ref<T>` is
on the wire. The CLI never splits `@` itself:

- `bd show` reads a selector holding `/` as a path id and pins it with `@`.
  It sends a BDP `get` (`GET {base}/{id}`, adding `?revision=REV` when
  pinned).
- The commands built from a service's reflection (`bd asbuilt`,
  `bd stdlib`) parse a value only when its parameter is reflected as a ref
  (`{"kind":"ref"}`, gastownhall/bdp#653). Every other value goes on as the
  string typed.

A pinned answer must carry the pinned revision as its `id.rev`; any other
answer is an error, never shown as that revision (gastownhall/bdp#716). The
tunnelled v0 operations take plain-string ids and have no revisions, so `@`
means nothing to them (gastownhall/beads#8714).

The served test tiers run over BDP with `BEADS_TEST_PROTOCOL=bdp`: the
server serves `--protocol both` and the client connects to its `/v-bdp`
with `--protocol bdp`. The served corpus (`backend/http/corpus`) judges each
call as the v0 request it stands for (`httpapi.BDPCallTarget`), so the v0
transcripts stay the goldens; the `bd serve` + `bd connect` parity tests in
`cmd/bd` (`connectArgsFor`) compare output across routes as they do over
v0. Unset, the tiers run over v0. `BEADS_TEST_BDP_FRONT=<bdp binary>`
instead puts bdp-rs's `rust:v0` front between client and server, an
independent implementation of the same mapping. A default
`bd serve` answers `/v-bdp`, `/bdp` and the paths under them with v0's
unrouted 404, which `TestDefaultSurfaceAnswersV0sUnrouted404`
(`internal/httpapi/mount_census_test.go`) pins. The discovery document's
`revision` is the pin's specRevision; `TestBDPDiscoveryRevisionIsThePins`
holds the two together, so a pin bump updates `bdpSpecRevision` and
`bdpVersion` in the same PR. The bring-up lands in small
slices under [#8319](https://github.com/gastownhall/beads/issues/8319). Each
slice that adds a BDP surface, file or test updates this page in the same
PR.

Over `--protocol bdp`, bd's issue commands send each v0 operation as a call
of `sys/packages/asbuilt/<operationId>`, and each call carries the headers
its v0 request carries: `Bd-Wire-Revision`, and `Bd-Project-Id` when the
workspace is pinned (`wire.Client.stampRequest`). bd serve's BDP scope hands
a call's headers to the v0 row it runs, so a drifted project or a wire floor
this build is below is refused on every call, as on `/v0`, not only at the
handshake, which baseline reads never make. The changefeed pull that carries
the v0 journal is stamped the same way. BDP's own primitives (`get`, `list`,
the writes, a generic `bd call`, `pull`, discovery) carry neither: they are
not bd's wire, and the connections that send them hold no project pin.

`bd bdp`, `bd call`, `bd pull`, `bd asbuilt` and `bd stdlib` open no store,
so they check read-only mode (`--readonly`, or `readonly: true`) themselves:
the four writes are refused, and a call is sent only when bd knows it changes
nothing (`wire.CallOnlyReads`: `sys/packages/stdlib/reflect`, or one of bd's
v0 operations that this build's copy of the v0 document routes as a `GET`).

## Known gaps

- **`call` does not honor `idempotencyKey` yet.** Core's
  `Request.idempotencyKey` collapses a retried call onto its first effect.
  bd serve reads the key but does not deduplicate on it, so a repeated
  mutating call with the same key runs again (a second `createIssue` without
  an explicit id, a second `addComment`). bd's own client never resends a
  call that may have run: it resends, with the same key, only a replayable
  read whose first attempt stalled or was reset, and a call the service
  refused for its credential, which never ran
  (`TestBDPCallsThatMayHaveRunAreNeverResent`). Another client must not rely
  on the key against bd serve.
- **No CI lane runs the BDP column.** No CI workflow sets
  `BEADS_TEST_PROTOCOL=bdp`, so the served tiers over BDP
  (`//internal/httpclient:httpclient_served_test`,
  `//backend/http:http_served_test` and the corpus's
  `//backend/http/corpus:corpus_served_test`) and the front-door matrix's
  bdp expectations (`backend/http/e2e_connect_front_door_test.go`) run only
  when someone runs them, for example
  `bazel test //internal/httpclient:httpclient_served_test --config=embedded --test_env=BEADS_TEST_PROTOCOL=bdp`.
  A v0 change can break them while CI stays green; CI's BDP coverage is the
  unit tests and `TestE2E_ConnectDetectsTheProtocol`.

## For every engineer

Build and test as usual. You don't fetch, update or read the BDP spec.

**A v0 test fails on your change.** These guard beads' own `/v0` promise:

- the default-surface golden, `TestDefaultSurfaceAnswersV0sUnrouted404`;
- the per-operation client wire golden, `TestV0ClientRequestsAreFrozen`
  (`internal/httpclient/v0_wire_golden_test.go`);
- the served corpus's request transcripts (see
  [Wire transcripts](../../backend/http/corpus/README.md#wire-transcripts));
- the wire-shape digest, `TestWireShapeDigest`
  (`internal/httpapi/wireshape`).

The `cmd/bd/protocol` tests guard the CLI's own contracts (`--json` shapes,
exit codes; see [CATALOG.md](../../cmd/bd/protocol/CATALOG.md)). None of
these is a BDP test, and none needs anything from the BDP repo. If you didn't
mean the change, fix your change. If you did, regenerate with the command
the failure prints, review the diff, and say in the PR what changed and why.
A `/v0` change also follows [bd-serve-v0.md](bd-serve-v0.md): a non-additive
change to an existing member bumps `wire_revision` and adds its history
entry in `openapi.v0.yaml`; an additive one needs neither. A `--json` change
follows CATALOG.md (`make corpus-regen`) and
[json-schema.md](../../docs/reference/json-schema.md), which say when it also
bumps `JSONSchemaVersion` in `cmd/bd/output.go`. The asbuilt projection derives
parameters from `openapi.v0.yaml`. The package projection derives its own
signatures from Lumen.

**A BDP test fails on your change.** No test of a BDP surface exists on
main yet; `TestVendoredBDPMatchesPin` fails only when `third_party/bdp/` is
edited by hand (see "The pin"). While
`--protocol` is experimental, a beads change may break a BDP surface
outright, but never silently: say so in the PR and file an issue on
gastownhall/bdp. BDP's conformance tests (a later slice) will add the exact
steps here, and to their failure messages, when they land. There is no
waiver file.

Two rules:

- Never hand-edit the vendored BDP copy or the pin, even with a bdp PR open.
  Only `scripts/bdp-vendor.sh` writes them: at a new checkpoint in a
  pin-bump PR (below), or at the same pin in the PR that adds a consumer of
  another bdp file. So the vendored bytes always equal a checkpoint that
  bdp has merged and tagged.
- If the spec looks wrong, file an issue on gastownhall/bdp. Don't code
  around it silently.

**Changing BDP itself.** The spec changes in gastownhall/bdp, on bdp's
schedule. A beads PR changes beads only. It never carries a spec edit and
never waits on a bdp PR. To change the spec, file the issue or open the bdp
PR yourself. Once bdp merges and tags the change, a pin-bump PR brings it
in.

## Releases

Nothing BDP-specific. Releases, release branches and hotfixes follow
[RELEASING.md](../../RELEASING.md) unchanged. Release notes make no
statement about BDP conformance, and no pin bump rides along with a
release.

## Bumping the pin

The pin moves only in a pin-bump PR approved by Julian Knutsen.

That approval is a step in merging to gastownhall/beads `main`: Julian gives
it when he reviews and merges the PR. Work on a fork or an integration branch
can move the pin as often as it needs to. It uses the same script and the
same kinds of tags, and needs no separate sign-off. A pin set there reaches
`main` only through a pin-bump PR that Julian approves.

- **Target.** An annotated bdp checkpoint tag, `spec/*` or a release tag
  `bdp-core-*` (for example `spec/v0.1` or `bdp-core-0.2.3-rc3.1`), whose
  commit is reachable from
  gastownhall/bdp `main`, as `scripts/bdp-vendor.sh` enforces. Never a
  branch tip, a fork, a lightweight tag or an untagged commit.
- **Forward only.** The new commit descends from the current one on bdp
  `main`. Reverting a bump PR, for example to clear a red main, restores the
  previous pin and is not a backward bump.
- **Its own PR.** The pin, the copy re-vendored byte-for-byte from the
  checkpoint, and only the beads changes the new checkpoint requires. A
  change to shared code lands first, in its own PR.
- **specRevision.** The last commit at or before the pinned commit that
  changed `specs/src/core/core.lumen` or `specs/src/bdp.md` (0.2.3; before
  it, the four profile documents under `specs/profiles/`). bdp's
  `scripts/canonical-spec-revision.mjs` computes it the same way: a plain
  `git log -1` over those files, not `--first-parent`, so it can
  be a merge inside a PR branch. It can differ from the pinned commit. The
  vendored copy has no git history to recompute it, so the pin records it.
- **What changed.** The PR lists the bdp changes between the two checkpoints
  that alter what `bd serve` or `bd connect` sends or accepts.

The spec and its checkpoints are written in gastownhall/bdp. bdp's
TypeScript kit is the reference at pin bumps; the Go conformance tests that
run here are beads' own.

## The pin

The vendored copy lives in `third_party/bdp/spec/`, at bdp's own paths, and
its pin and lock is `third_party/bdp/bdp.pin`. The pin records the
checkpoint the copy was taken from (repository, tag, tag object, commit,
specRevision and the rule that derives it) and, for each vendored file, its
size, sha256 and git blob id. `scripts/bdp-vendor.sh` writes both. bdp's
MIT notice is also listed in `THIRD_PARTY_LICENSES`.

The pin's `lock` line is the sha256 of all its other non-comment lines.
Two PRs that each change `bdp.pin`, such as a consumer slice and a pin
bump, therefore always conflict on that line, even when they touch
different files, and git can never merge them into a pin that mixes two
checkpoints' bytes. The PR that merges second takes main's `bdp.pin`
(`git checkout origin/main -- third_party/bdp/bdp.pin`) and reruns the
script: at main's tag in a consumer slice, at its new tag in a pin bump.
Never resolve a `bdp.pin` conflict by hand.

`TestVendoredBDPMatchesPin` (`third_party/bdp/pin_test.go`) fails when a
file under `spec/` is changed, added or removed, when `bdp.pin` is
malformed, its non-comment lines are not in the script's exact format or
its `lock` line does not match them, or when bdp's `LICENSE` is missing.
It cannot check the checkpoint itself (tag, tag object, commit,
specRevision) without bdp's history, so the reviewer of every PR that
touches `bdp.pin` runs `scripts/bdp-vendor.sh <bdp checkout> <tag> --check`
against a full, freshly fetched clone of gastownhall/bdp.

The copy holds only files with a named consumer: bdp's `LICENSE`, and
0.2.3 Core's normative source (`specs/src/core/core.lumen`) and its
generated OpenAPI and JSON Schema (`specs/generated/`), which `bd serve`'s
BDP surface (a later slice) will read. Until it lands, nothing in beads
reads them. A slice that adds a consumer of another bdp file
adds the path to the script's list, with the consumer beside it, and reruns
the script at the same pin. bdp's TypeScript, its conformance catalogs,
development data and fixtures, and spec prose are not vendored: nothing in
beads runs or reads them. Failure messages link to the spec at the pinned
commit instead.

**Re-pinning.** Run `scripts/bdp-vendor.sh <bdp checkout> <tag>` from a
full (not shallow), freshly fetched clone of gastownhall/bdp, for a new
annotated checkpoint tag (`spec/*` or `bdp-core-*`) reachable from bdp
`main`. It refuses a lightweight tag, a tag outside those two families, a commit not reachable from the checkout's
`origin/main`, and a commit that does not descend from the current pin.
`scripts/bdp-vendor.sh <bdp checkout> <tag> --check` verifies a tree
without writing. It compares the tree with what `<tag>` generates and does
not check the direction, so the reviewer of a pin bump also runs
`git -C <bdp> merge-base --is-ancestor OLD NEW`, which exits 0 only for a
forward move; OLD is the commit in main's `bdp.pin`. The pin-bump PR shows
the `bdp.pin` diff (the vendored bytes are marked generated, so their diff
collapses) and `git -C <bdp> log --oneline OLD..NEW -- <vendored paths>`.
Julian Knutsen approves it.

`TestBDPDiscoveryRevisionIsThePins` (`internal/httpapi`) checks that the
specRevision `bd serve` advertises equals the pin's.
