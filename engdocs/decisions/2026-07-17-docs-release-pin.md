# Decision record: the docs describe the pinned release, not main

Date: 2026-07-17
Decided by: Chris Sells
Status: settled — do not relitigate without new information

Scope: which bd version the user docs (`docs/`) — hand-written pages and the
generated CLI reference — are written against and validated against.

## The problem

The Mintlify site publishes from `main`, but users run the latest release.
Between a release tag and the next release, `main` accumulates commands,
flags, and behavior no released binary has; docs generated from `main`'s
source then document features users cannot run (as happened between v1.1.0
and this decision: storage backends, pool claiming, `bd migrate --force`,
four unreleased commands).

## Decisions

### 1. The published docs describe the latest release

Hand-written pages state what the released binary does. The docs homepage
names the release it documents and links its release notes. Features that
exist only on `main` are not documented — no "coming soon" warnings, no
future-feature pages.

### 2. The generated CLI reference is pinned via docs/cli-docs.pin

`docs/cli-docs.pin` names the release tag. The docs pipeline
(`scripts/generate-cli-docs.sh`, `scripts/check-doc-flags.sh`,
`scripts/check-cli-docs-drift.sh`) builds bd from that tag
(`scripts/resolve-docs-bd.sh`, CGO_ENABLED=0 `-tags gms_pure_go` — CI's
canonical build) and generates/validates the committed docs against it. A
binary supplied on the command line is ignored while the pin is set
(`BD_DOCS_IGNORE_PIN=1` bypasses, e.g. to preview an unreleased emitter).
The pin is bumped as part of each release, followed by
`./scripts/generate-cli-docs.sh`.

Why: the drift gates stay (docs remain regenerable and hand-edit-proof), but
they now enforce the policy in decision 1 instead of docs-match-main.

### 3. Legacy-emitter releases are bridged in docsmint

Releases up to v1.1.0 emit the CLI reference in the pre-overhaul Docusaurus
form (`website/docs/cli-reference/`). `tools/docsmint` detects that layout
and converts it to the generic staging form before its normal Mintlify
transform (`tools/docsmint/legacy.go`). At the 1.4.0 pin,
[`writeGeneratedCLIDocs`](https://github.com/gastownhall/beads/blob/v1.4.0/cmd/bd/help_all.go#L295) writes `build/cli-docs/`
directly. The shim now matters only for regenerating older releases.

### 4. Hidden escape hatches are not documented

`BD_ALLOW_REMOTE_MIGRATE` (and equivalents added later, e.g. a `--force`
migrate flag) stay out of the user docs. The remote-migrate gate prints its
own operator guidance by design; docs defer to it rather than teaching
agents a ready-to-run bypass.

## Implementation review, 2026-12-16

On [PR #8811](https://github.com/gastownhall/beads/pull/8811) the
[release checklist](../../RELEASING.md#documentation-site-mintlify) pairs
`docs/cli-docs.pin` with three hand-maintained labels.
The [Mintlify banner](../../docs/docs.json) reaches readers who enter
through a command page. The [homepage](../../docs/index.md) and
[README](../../README.md) identify the same stable release. Mintlify
publishes from `main`, so a branch preview cannot establish publication.

[Generation](../../scripts/generate-cli-docs.sh) checks the reference and
CLI navigation against the pin. [Docsync](../../test/docsync/docsync_test.go)
checks navigation and links with `TestMintNavigationPagesExist`,
`TestEveryDocsPageIsPublished` and `TestDocsSiteLinks`. Neither compares
the pin with GitHub Latest or exercises the examples. The pure-Go docs
binary cannot initialize embedded Dolt in 1.4.0. Executable examples
need an embedded-capable build of the pinned release
([#8812](https://github.com/gastownhall/beads/issues/8812)).

The [upgrade guide](../../docs/getting-started/upgrading.md) retains
the [release warning](https://github.com/gastownhall/beads/releases/tag/v1.4.0)
to unset standing consent. It directs the operator to the refusal for
server-specific consent. The released CLI help itself exposes overrides.
Development configuration belongs in [CLI compatibility](../cli-compatibility.md).

The [export coverage](../../test/docsync/export_contract_test.go) and
[blocked flag repair](../../scripts/is_blocked_repair_docs_test.go) tests
check the manual procedures in the release docs and the newer behavior in
[CLI compatibility](../cli-compatibility.md). When a release includes
those features, move the guidance and its checks together.

## Getting Started, 2026-12-16

The [Quick Start](../../docs/getting-started/quickstart.md) shows the prompts from
`bd init` and the IDs printed by `bd create`. Readers use their own IDs
to see a blocked review become ready. The [tour](../../docs/getting-started/tour.md)
replaces the longer introductory walkthrough. A reader assigns a review
before letting two agents claim separate writing tasks in one workspace.
[Sync Setup](../../docs/getting-started/sync-setup.md) covers asynchronous
sharing across clones, where two people can claim the same task before
syncing. The [agent guide](../../docs/getting-started/agents.md) covers
resuming work in a new session.

The [authoring guide](../../.claude/skills/beads-docs/SKILL.md) sets out
how to test those examples. The [trials](../plans/0002-learning-beads.md#what-the-trials-showed)
verified the queue transitions and independent claims on Linux.
Installation time and interactive Claude Code sessions remain unverified.
