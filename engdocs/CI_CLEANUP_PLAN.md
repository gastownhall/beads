# CI Cleanup Plan

Last reviewed: 2026-12-03

Freshness source: `engdocs/CI_REQUIRED_CHECK_TOPOLOGY.md`,
`engdocs/CI_TEST_SURFACE_AUDIT.md`, `.github/workflows/*.yml`,
`.github/scripts/ci-scope.sh`, `.bazelrc`, `.buildflags`, `.golangci.yml`,
`scripts/ci/pr-lint.sh`, `scripts/pr-lint/`, `Makefile`, package test
manifests, and maintainer decision review.

This document records the CI cleanup plan agreed in 2026-05 and how it was
carried out. The current topology is in
[`CI_REQUIRED_CHECK_TOPOLOGY.md`](CI_REQUIRED_CHECK_TOPOLOGY.md) (Current
State) and [`TESTING.md`](TESTING.md);
[`CI_TEST_SURFACE_AUDIT.md`](CI_TEST_SURFACE_AUDIT.md) is the 2026-05 baseline
inventory.

> **Status (reviewed 2026-12-03).** The plan's first stage landed on `main` in
> #4211 (2026-05-29): the wrapper scripts, the `pr.yml`/`pr-risk.yml`/`main.yml`
> split, the aggregate gates, the package gates and the `testing.Short()`
> cleanup. Its tier and wrapper design was then superseded by the move of CI to
> Bazel in 2026-10 (#7316, #7341, #7353, #7354): the Linux Go tiers, nogo lint
> and the repository guards run as `bazel.yml` lanes called from `pr.yml`, the
> required checks are `CI Gate / Required` and `PR Risk Gate / Required`
> (ruleset active since 2026-09-29, merge queue since 2026-10-23), and
> `ci-measurements.yml`, `scripts/ci/pr-policy.sh` and the `build-artifacts`
> job are gone. The Docusaurus website and its gate were removed in 2026-07
> (52aea3f7e). Sections below marked *Superseded* record the 2026-05 to
> 2026-09 design and are kept as history; the other sections were checked
> against `main` on 2026-12-03 and summarize the current state. Where they
> differ, the workflow files, the `Makefile` and the live ruleset win.

## Goals

- Make every important CI tier reproducible through a repository-owned command.
- Keep PR checks fast, required, and Linux-only unless risk justifies more.
- Run expensive platform and integration coverage on `main`, manual dispatch, or
  scheduled background jobs after measuring wall-clock cost.
- Make release/package checks rerun release-critical validation before
  publishing, independent of earlier `main` success.
- Preserve current behavior first, then measure and promote additional suites.

## Non-Goals

- Do not make `.test-skip` part of CI. It is a local human optimization file.
- Do not run the full macOS or Windows Go suites on PRs. Targeted Windows jobs
  (liveness, small packages, worktree remove, make shell) and the macOS/Windows
  doc-freshness and preflight legs run on every PR, not in a merge group; the
  full macOS `-race -short` suite runs on push to `main` only.
- No CI job collects coverage today (the Codecov leg was removed in #7316). If
  one is added, an upload failure must not block PRs or `main`.
- Do not broaden `pull_request_target` usage for package validation.

## Tier Model

> *Superseded.* The PR and measurement tiers are gone: the required checks are
> the aggregates `CI Gate / Required` (`pr.yml`, which calls `bazel.yml`'s
> lanes) and `PR Risk Gate / Required` (`pr-risk.yml`, the Nix flake check),
> and `ci-measurements.yml` was removed in #7354. The main, nightly and release
> tiers live on in the push runs on `main`, `nightly.yml` and `release.yml`'s
> package gates. `.github/scripts/ci-scope.sh` decides what each event runs: a
> PR runs every job, a merge group the fast set, a push to `main` the
> complement plus `bazel.yml`'s own push run of every lane. Nightly is a fresh
> `bazel.yml` run (`nightly.yml`). The table below is the 2026-05 plan.

| Tier | Trigger | Required | Platform | Purpose |
|---|---|---:|---|---|
| `pr-core` | Every PR and merge queue run | Yes | Linux | Fast baseline Go validation for the shipped default path. |
| `pr-policy` | Every PR and merge queue run | Yes | Linux | Repository policy checks that should fail before expensive tests matter. |
| `pr-lint` | Every PR and merge queue run | Yes | Linux | Required `gofmt` and `golangci-lint` gate. |
| `pr-risk-*` | PRs matching risky paths or maintainer labels | Yes when applicable | Linux | Descriptive risk checks such as embedded, regression, Nix, packages, and release paths. |
| `main-*` | Every push to `main` | Yes for branch health | Linux plus selected macOS/Windows | Detect after-merge issues from direct pushes and platform-specific behavior. |
| `measure-*` | Manual dispatch | No | Per suite | Collect wall-clock and sharding data before promoting suites. |
| `nightly-*` | Scheduled/manual | No, but failures require triage | Linux unless measured otherwise | Expensive background coverage not ready for every `main` push. |
| `release-*` | Tags/manual release | Yes before publish | Per artifact | Re-run release-critical checks and publish only after package gates pass. |

`merge_group` means GitHub Merge Queue. It runs the fast set: the Linux jobs
and the Bazel lanes except the Dolt tiers, with no Windows, macOS or Nix job;
the push to `main` that lands the batch runs the rest. The ruleset's
`merge_queue` rule (squash, `ALLGREEN`) has been active since 2026-10-23, so
PRs into `main` land through the queue; only bypass actors can merge around
it (`CI_REQUIRED_CHECK_TOPOLOGY.md`, Merge Queue).

## Required PR Checks

Every PR, including docs-only PRs, must pass `CI Gate / Required` and
`PR Risk Gate / Required`. `pr.yml` has no path filter, and its gate requires
the Bazel lanes, `fast-checks`, the doc-flag check, the package gates and, on
a pull request, the Windows and macOS jobs `test-windows-liveness`,
`worktree-remove-windows`, `windows-make-shell`,
`check-doc-freshness-platforms` and `pr-preflight-platforms`
(`test-windows-small` runs but does not gate). `PR Risk Gate / Required`
requires `test-nix`. A merge group excuses the platform jobs and `test-nix`;
the push to `main` runs them.

## Wrapper Conventions

> *Superseded as the CI entry point.* CI tiers are Bazel lanes; their local
> twins are `make test` and the `bazel test --config=<lane>` commands in
> `TESTING.md`. Of the `scripts/ci/` wrappers, only the package wrappers gate
> CI (`make ci-package-*`), and `complexity.sh` feeds `pr.yml`'s advisory
> report; `pr-core.sh` and `pr-lint.sh` remain as local entry points, and the
> rules below still hold for them.

Repository-owned wrappers under `scripts/ci/` are the supported tier
entrypoints. Make targets should be aliases for discoverability, not a second
implementation of command policy. A wrapper may delegate shared policy to one
repository-owned Go driver when production tooling also needs the same
shell-free contract.

Wrapper rules:

- Auto-detect the repository root from the script path.
- Source `.buildflags` except for explicitly special modes such as no-CGO or
  unsupported-install checks.
- Do not require a clean worktree.
- Clean up temporary files that the wrapper creates.
- Use `scripts/ci/lib/timing.sh` for new measured command blocks.
- Keep CI-specific reporting such as JUnit and artifacts in the workflow layer
  unless the wrapper needs to own the behavior.

## Build Artifact Stage

> *Superseded.* The `build-artifacts` job and its consumers were retired in
> #7353 (2026-10-07). `bazel.yml`'s `test` lane packages `bd-linux-gms-pure`,
> `SHA256SUMS` and `build-manifest.txt` (`scripts/ci/package-bazel-bd.sh`) as a
> one-day artifact for debugging; no job depends on it. The package gates build
> their own `bd`. The static gates are Bazel tests plus `pr.yml`'s
> `fast-checks`. This section is the 2026-05 design.

Target CI topology should start with a required Linux `build` stage that owns
static validation and expensive reusable compilation. Test, package, smoke, and
risk jobs should depend on that stage and consume its artifacts instead of
rebuilding equivalent binaries independently.

The first-stage job should include:

- Static/policy gates: build-tag policy, unsupported install guidance, version
  consistency, generated CLI docs freshness, `.beads/issues.jsonl` protection,
  `gofmt`, and `golangci-lint`.
- A Linux `bd` subprocess binary built with the repository default build tags
  from `.buildflags`.
- Artifact checksums and a short build manifest recording commit, Go version,
  build tags, and artifact names.
- Shard manifests for any measured stable shards so downstream jobs test the
  same commit-derived assignment.

Artifacts should use short retention and immutable names scoped to the run, not
branch-global names. Downstream jobs should verify the checksum when practical
and pass the downloaded `bd` path through `BEADS_TEST_BD_BINARY` for
subprocess-style tests.

Initial artifact set:

| Artifact | Producer | Consumers |
|---|---|---|
| `bd-linux-gms-pure` | Linux build stage | PR/main smoke, package checks, cross-version smoke candidate, `cmd/bd` subprocess tests through `BEADS_TEST_BD_BINARY`. |
| `linux-integration-packages-*` | Linux build stage or integration setup | No-short integration package shards. |
| `linux-integration-cmd-bd-tests-*` | Linux build stage or integration setup | `cmd/bd` integration shards. |
| `embedded-test-binaries` | Embedded build stage when applicable | Embedded storage and `cmd/bd` shards. Existing workflow already follows this pattern. |
| `bd-cmd-test-linux-integration-race` | Future measured build stage | Candidate replacement for `go test` compilation in `cmd/bd` integration shards. |

Do not share Linux artifacts with macOS or Windows jobs. Platform-specific
main/release jobs need their own build stages if they should reuse artifacts.
Do not reuse untrusted PR artifacts in privileged release workflows; release
jobs must build or verify release artifacts in the release context.

For PR and merge queue, the target shape is:

1. `build`: required static validation plus reusable Linux artifacts.
2. `pr-core`: required Linux short tests, consuming the prebuilt `bd` binary for
   subprocess tests.
3. Optional required-when-applicable risk jobs, also consuming build artifacts.

For `main`, keep the same first-stage pattern but broaden consumers to the
measured main lanes: Linux no-short integration, embedded, regression, coverage,
macOS short, and Windows smoke. Main can tolerate more jobs than PRs, but should
still avoid rebuilding the same Linux candidate binary in each consumer.

The initial implementation (#4211) added the `Build Artifacts` CI job. It ran `make ci-pr-policy`, `make ci-pr-lint`, builds
`bd-linux-gms-pure`, wrote `SHA256SUMS` and `build-manifest.txt`, then uploaded
the run-scoped `ci-build-artifacts` artifact. The first consumers were
`PR Core (wrapper timing)`, `Test (ubuntu-latest)`, and
`Test (storage domain + uow)`, all of which verified `SHA256SUMS`; the Linux test
consumers passed the binary through `BEADS_TEST_BD_BINARY` for subprocess tests.

### `pr-core`

> *Superseded.* PR core is now `bazel test //... --config=ci` (`.bazelrc`
> `test:prcore`): race, `-short`, `-test.skip=^TestEmbedded`,
> `BEADS_TEST_SKIP=dolt`, with the Dolt and embedded test tags excluded. The
> rules list below still holds.

Initial wrapper behavior must preserve the current Linux PR command exactly:

```bash
source ./.buildflags
go test -race -short -skip '^TestEmbedded' ./...
```

The underlying test contract had to remain identical during the first
migration.

Additional rules:

- Use `.buildflags` so `gms_pure_go` remains the default shipped path.
- Keep `-race`.
- Keep `-short` initially only to avoid behavior drift.
- Do not generate coverage in PRs.
- Do not read `.test-skip`.

### `pr-policy`

There is no separate `pr-policy` wrapper since #7354 (`scripts/ci/pr-policy.sh`
and `make ci-pr-policy` were removed: every check it ran is a Bazel test or a
`pr.yml` job). The checks now run as:

- Build tag policy: `//scripts/repochecks:build_tags_test`.
- Unsupported `go install` guidance: `//scripts/repochecks:go_install_guidance_test`.
- Version consistency: `//internal/versioncheck:versioncheck_test`.
- CLI flag freshness: `pr.yml`'s `Check doc flags freshness` job
  (`scripts/check-doc-flags.sh`).
- PR guard for `.beads/issues.jsonl` changes and the migration delta:
  `pr.yml`'s `fast-checks` job.

### `pr-lint`

Lint is required. Since #7341 it is nogo under Bazel, not golangci-lint:
`make ci-pr-lint` (`scripts/ci/pr-lint.sh`, which runs the checkout-local
`scripts/pr-lint` Go driver) runs nogo (the `go vet` checks plus the linters
`.golangci.yml` enables) natively and cross-configured for windows/amd64 and
darwin/arm64 without cgo. Every run covers the whole tree, not a PR's diff. In
CI the same analysis gates through `bazel.yml`'s `test` lane (native) and
`release cross-compile` lane (cross). gofmt is `//scripts/repochecks:fmt_test`.
See `engdocs/LINTING.md`.

Known false positives must be handled in `.golangci.yml` or with targeted
`//nolint` comments. CI should not use a tolerated failing lint baseline.

## Risk Checks

> *Superseded.* No `pr-risk-*` job or detector job exists, and no
> `run-embedded`/`skip-embedded`/`run-regression`/`skip-regression` label is
> read. The embedded and regression tiers became unconditional, required
> Bazel lanes (regression is `//tests/regression:regression_test` in
> `bazel-cmd-dolt`); Bazel's cache makes an unaffected PR a cache hit. The only
> path-detected checks left are the MCP/npm package gates
> (`scripts/ci/detect-package-gates.sh`), which pass without running when not
> applicable. PR Risk now holds only the Nix flake check. This section is the
> 2026-05 design.

Use separate, descriptive jobs rather than one broad "extra tests" job:

- `pr-risk-embedded`
- `pr-risk-regression`
- `pr-risk-nix`
- `pr-risk-packages`
- `pr-risk-release`

Use the robust path-gated required-check pattern:

1. A detector job always runs and decides which risk checks are applicable.
2. Each required risk check reports success when it is not applicable.
3. Applicable checks fail normally on command failure.

Embedded Dolt coverage is risk-gated on PRs and always runs on `main`. Add a
maintainer `run-embedded` label and a rare maintainer-only `skip-embedded`
override. Regression coverage follows the same pattern with `run-regression`
and `skip-regression`, while still running on every `main` push.

## Main Branch Checks

`main` should run as much as practical. Direct pushes to `main` are possible
only for the ruleset's bypass actors, so after-merge detection still matters.

Current main policy:

- `bazel.yml`'s own push run runs every Bazel lane: PR core, the embedded and
  Dolt tiers (regression is in `bazel-cmd-dolt`), and no-short integration
  (the `integration` lane, also on every PR).
- `pr.yml` and `pr-risk.yml` run the push complement: the Windows, macOS and
  Nix jobs.
- `main.yml` runs the full macOS suite:
  `go test -tags gms_pure_go -v -race -short -timeout=30m -skip '^TestEmbedded' ./...`.
- `main.yml` runs Windows smoke only: build, `version`, and `help`.
- A red push run opens a `ci/main-red` issue (`main-ci-alert.yml`).

No CI job collects coverage (see Non-Goals).

The `main` branch may fail after merge as a cost tradeoff, but failures should
be fixed forward or reverted promptly.

## Measurement Workflow

> *Superseded.* `.github/workflows/ci-measurements.yml` was added in #4211 and
> deleted in #7354 (2026-10-07), once the tiers moved to Bazel, where
> per-target timings come from the critical-path report (`bazel.yml`'s
> `Critical-path report` step, `tools/bazel/critpath.py`). `nightly.yml` is
> now named `Nightly` and takes no suite input, and no workflow uses
> `gotestsum`. This section and the two measurement records below are kept as
> history: their present-tense statements describe that workflow as it was.

Add a manual-dispatch workflow before changing tier breadth.

Initial implementation lives in `.github/workflows/ci-measurements.yml` on
branch `ci/bd-am3.1-wrapper-commands`. It is manual-only for human operators:
direct `workflow_dispatch` when available, or `workflow_call` from the existing
nightly workflow while the new workflow file is still branch-local. It measures
one selected suite per dispatch so maintainers can control macOS, package, and
integration cost.

Until `.github/workflows/ci-measurements.yml` exists on `main`, dispatch it from
the branch through the existing `Nightly Full Tests` workflow by selecting any
suite other than `full-test`. After the measurement workflow is on `main`, it
can be dispatched directly.

Measurement requirements:

- One sample per suite is enough initially.
- Measure per command, not only per job, so future sharding decisions have data.
- Use a shared `scripts/ci/lib/timing.sh` helper in new wrappers.
- Print timing summaries to logs and `$GITHUB_STEP_SUMMARY`.
- Preserve command exit codes; measurement jobs should fail visibly when the
  measured command fails.
- Retain artifacts for seven days.
- Pin `gotestsum`; replace current `gotestsum@latest` opportunistically when
  touching nearby workflow code.
- Use `gotestsum` for Linux Go measurement outputs. Install it one-off in the
  workflow rather than making wrappers depend on it.

Selectable measurement suites:

- `pr-linux`: PR policy, core, and lint command timings on Linux with JUnit for
  the core Go test command.
- `macos-short`: current macOS short Go test shape.
- `macos-candidates`: macOS no-short and integration-tag candidates.
- `linux-integration`: current nightly-style integration run with
  `BEADS_TEST_SKIP=dolt`.
- `linux-integration-sharded`: same Linux integration command split across six
  stable Go package shards. Each shard uploads the package list and JUnit
  output so wall-clock tails can drive the promotion shard count.
- `linux-integration-hybrid-sharded`: the measured next iteration after
  package sharding exposed `cmd/bd` as the tail. It keeps six package shards for
  everything except `cmd/bd`, then runs `cmd/bd` across eight top-level test
  name shards.
- `linux-integration-hybrid-16-sharded`: follow-up measurement for the same
  hybrid shape, but with `cmd/bd` split across sixteen top-level test name
  shards.
- `linux-integration-hybrid-prebuilt-sharded`: follow-up measurement that
  prebuilds one `bd` subprocess binary, then runs the hybrid shape with six
  package shards and eight `cmd/bd` test-name shards.
- `linux-integration-coverage`: same integration shape with coverage generation
  and a coverage summary, but no threshold.
- `cross-version-smoke`: one previous-release smoke sample, optionally pinned
  by workflow input.
- `nix`: full `nix build .#default`.
- `mcp-package`, `npm-package`, and `website`: package and documentation probes
  for measurement. These are not promoted gates yet.

Measure at least:

- Current Linux `pr-core`, policy, and lint timing.
- Current macOS short Go test command.
- macOS no-short/integration candidates.
- Linux no-short integration preserving current nightly shape:
  `BEADS_TEST_SKIP=dolt` with `-tags=integration,gms_pure_go`.
- Linux no-short integration with coverage, matching the current nightly signal.
- A cross-version smoke sample.
- Full `nix build`.
- Package checks for MCP, npm, and website.

### Initial Wrapper Measurement Snapshot

First sample: PR #4211, workflow run 26549957718, commit
`c5fd8fc34b3f28ab5a507b02a8fc9f1faf051d13`.

This sample was collected from additive wrapper jobs on the cleanup branch, not
from `main`. Treat it as a measurement smoke test and first baseline only; do
not make final tiering or sharding decisions from one run.

| Wrapper | Job wall clock | Wrapper command timing | Current long pole |
|---|---:|---:|---|
| `pr-policy` | 91s | 65s | `build bd for docs checks` at 53s |
| `pr-core` | 593s | 577s | `go test -race -short -skip '^TestEmbedded' ./...` |
| `pr-lint` | 211s | 143s, plus 54s tool install | `golangci-lint` at 143s |

Same-run job-level observations:

- Existing Linux short test job took 607s, matching the new `pr-core` wrapper
  shape closely enough for the first no-drift check.
- macOS short test took 383s; keep it off PRs and measure again before deciding
  whether to shard main-platform coverage.
- Windows smoke took 237s; keep it as smoke-only until there is evidence that
  broader Windows tests are worth the queue cost.
- Embedded Dolt had a slow-shard tail: storage 355s, cmd 19/20 403s, cmd 7/20
  387s, and cmd 4/20 334s. Sharding decisions should use repeated samples.

Second sample: branch-dispatched `pr-linux` measurement via `Nightly Full
Tests`, workflow run 26551186971, commit
`f4918fdaf97d659b568068ad2c1cfee88c8f118d`.

| Command | Duration | Notes |
|---|---:|---|
| `install gotestsum` | 10s | Pinned `gotestsum@v1.13.0`. |
| `install golangci-lint` | 41s | Pinned `golangci-lint@v2.9.0`. |
| `pr-policy wrapper` | 46s | Long pole was docs-check binary build at 32s. |
| `pr-core gotestsum` | 461s | Uploaded `pr-core-junit.xml` artifact. |
| `pr-lint wrapper` | 17s | Excludes lint tool install because install is measured separately. |

The full job wall clock was 607s. An earlier branch-dispatched run,
26550681849, failed visibly in `pr-core gotestsum` after 566s with
`TestInitRepairsPermissiveBeadsDir` hitting a `TempDir RemoveAll` cleanup error
for a non-empty `.git` directory. The workflow now continues independent
commands after a failure and exits nonzero at the end, so later samples still
collect lint timing when core flakes.

### Branch Measurement Batch

The first broad batch was dispatched from branch
`ci/bd-am3.1-wrapper-commands`, commit
`35135f235e49051bb777bcbb31d95291766eb190`, through `Nightly Full Tests` while
the reusable measurement workflow was still branch-local.

| Suite | Run | Job wall clock | Result | Command timings |
|---|---:|---:|---|---|
| `website` | 26552244751 | 72s | Pass | `npm ci` 9s; typecheck 1s; `llms-full` 1s; build 45s. |
| `nix` | 26552243745 | 209s | Pass | `nix build .#default` 197s. |
| `macos-short` | 26552238862 | 392s | Pass | macOS short Go test 316s. |
| `macos-candidates` | 26552239802 | 774s | Fail | no-short Go test 370s; integration-tag Go test 341s. |
| `linux-integration` | 26552240869 | 664s | Fail | install `gotestsum` 10s; integration Go test 632s. |
| `linux-integration-coverage` | 26552241818 | 818s | Fail | install `gotestsum` 13s; integration coverage Go test 790s; manual coverage summary from artifact was 37.9%. |
| `cross-version-smoke` | 26552242789 | 163s | Fail | candidate binary build 150s; previous-release smoke failed before running because no release tag was resolved. |
| `npm-package` | 26552245608 | 201s | Fail | package binary build 161s; install 0s; `npm run test:all` 23s. |
| `mcp-package` | 26552246442 | 173s | Fail | install `uv` 8s; package binary build 150s; `uv sync` 2s; Ruff failed before later checks ran. |

Failure modes from this batch:

- `macos-candidates`: no-short passed, but integration-tag tests failed in
  `internal/beads` on symlink deduplication, in `internal/doltserver` with
  repeated `fatal: empty ident name not allowed`, and in `internal/storage/dolt`
  on missing `depends_on_external`.
- `linux-integration` and `linux-integration-coverage`: both reported
  `cmd/bd TestAutoMigrateOnVersionBump_NoDatabase` through gotestsum and failed
  three `internal/storage/dolt` routing tests because `depends_on_external` was
  missing from the queried schema.
- `cross-version-smoke`: the workflow did not pass an explicit release tag and
  the script could not infer one. The measurement workflow now resolves the
  latest GitHub release tag when the input is empty.
- `npm-package`: the Claude Code for Web simulation failed because the expected
  JSONL file was not created. The measurement workflow now continues to the
  package dry-run after `test:all` failures.
- `mcp-package`: Ruff found 130 errors. The measurement workflow now continues
  through mypy, pytest, and build after independent package check failures.

Initial tiering read:

- `website` and `nix` are cheap enough to be good PR-risk or main candidates,
  pending path-gating policy.
- `macos-short` is feasible for `main` but still too expensive for default PRs.
- Linux integration and coverage are close to 11-14 minutes per unsharded job
  and currently fail, so measure sharding and fix failures before promotion.
- Package gates need cleanup before they can protect releases or risk paths.

Follow-up robustness reruns used commit
`d6b1314d8a7ab2c85656cfa440ca2c4cd8620087`, after the measurement workflow was
updated to continue independent package commands and resolve the default smoke
release tag:

| Suite | Run | Job wall clock | Result | Added signal |
|---|---:|---:|---|---|
| `cross-version-smoke` | 26552895263 | 171s | Pass | Auto-resolved `v1.0.4`; candidate build 149s; upgrade smoke 7s. |
| `npm-package` | 26552895239 | 212s | Fail | Binary build 154s; install 2s; `test:all` still failed after 23s; pack dry-run succeeded in 13s with 7 files, 79.9 MB package size, and 189.5 MB unpacked size. |
| `mcp-package` | 26552895273 | 264s | Fail | Install `uv` 2s; binary build 156s; `uv sync` 2s; Ruff failed with 130 errors; mypy failed with 4 errors in 2 files after 13s; pytest failed after 72s with 5 failed, 190 passed, 5 skipped, and 15 errors; build still succeeded. |
| `linux-integration-coverage` | 26552895222 | 856s | Fail | Install `gotestsum` 13s; coverage Go test failed after 821s with the same four failures as the first sample; coverage summary still ran and reported 37.9%. |

Roadmap updates from the measurement evidence:

- Keep the wrapper timing jobs additive until branch protection can switch to
  `pr-core`, `pr-policy`, and `pr-lint` by name.
- Promote `cross-version-smoke` to use explicit or auto-resolved release tags;
  the candidate build dominates its runtime, while the smoke scenarios are
  cheap once the binary exists.
- Treat `website` and `nix` as good first PR-risk candidates because they are
  relatively cheap and already green in the measurement workflow.
- Do not promote `npm-package` or `mcp-package` as blocking gates until the
  measured package failures are fixed. They are still release-critical checks,
  so cleanup should happen before release workflow hardening.
- Do not promote Linux integration coverage yet. It is currently red and near
  the upper end of the 25-minute total main-branch budget before sharding.
- Use the collected per-command timings to shard around the long poles: Go
  package tests, candidate binary builds for package/smoke jobs, and macOS
  integration-tag tests.

Action taken from this evidence:

- Added `linux-integration-sharded`, a six-way package-sharded measurement lane
  for the no-short Linux integration command. The first sharded run should
  replace the unsharded `linux-integration` sample for main-promotion sizing;
  keep unsharded coverage as a background measurement until coverage merge and
  shard-count policy are explicit.

First sharded run: 26569078396, commit
`ca22fe505a55594cae67124190540c3c9ee2a5f6`.

| Shard | Go test time | Result | Read |
|---:|---:|---|---|
| 1/6 | 542s | Pass | Tail shard; contains `cmd/bd` and `internal/doltserver`. |
| 2/6 | 179s | Pass | Contains `internal/storage/dolt`; no longer the tail under package sharding. |
| 3/6 | 174s | Fail | `internal/beads` duplicate `TestMain`; fixed after this run by moving integration setup behind the existing package `TestMain`. |
| 4/6 | 174s | Pass | Package shard is in the same range as shards 2/3. |
| 5/6 | 36s | Pass | Lightweight shard. |
| 6/6 | 77s | Pass | Lightweight shard. |

Follow-up after fixing the `internal/beads` duplicate `TestMain`: 26569719809,
commit `bc78a25a8c3773012c476ecd9adb275770e75f05`.

| Shard | Go test time | Result |
|---:|---:|---|
| 1/6 | 542s | Pass |
| 2/6 | 177s | Pass |
| 3/6 | 177s | Pass |
| 4/6 | 170s | Pass |
| 5/6 | 38s | Pass |
| 6/6 | 61s | Pass |

Package sharding is useful but not enough by itself: the full wall-clock tail is
still the `cmd/bd` shard. The next optimization should split `cmd/bd` by
top-level test names, then keep package sharding for the remaining packages.
The `linux-integration-hybrid-sharded` measurement suite implements that next
shape.

First hybrid run: 26596629423, commit
`7bfe2dc55cf257a179f121b33ed7f327a3e20dac`.

| Shard group | Shard | List time | Go test time | Job wall clock | Result |
|---|---:|---:|---:|---:|---|
| Packages | 1/6 | 15s | 43s | 89s | Pass |
| Packages | 2/6 | 13s | 177s | 219s | Pass |
| Packages | 3/6 | 15s | 156s | 199s | Pass |
| Packages | 4/6 | 14s | 173s | 218s | Pass |
| Packages | 5/6 | 13s | 37s | 81s | Pass |
| Packages | 6/6 | 13s | 73s | 115s | Pass |
| `cmd/bd` | 1/8 | 186s | 352s | 567s | Pass |
| `cmd/bd` | 2/8 | 185s | 356s | 570s | Pass |
| `cmd/bd` | 3/8 | 183s | 356s | 570s | Pass |
| `cmd/bd` | 4/8 | 184s | 378s | 596s | Pass |
| `cmd/bd` | 5/8 | 188s | 375s | 592s | Pass |
| `cmd/bd` | 6/8 | 184s | 363s | 576s | Pass |
| `cmd/bd` | 7/8 | 149s | 299s | 479s | Pass |
| `cmd/bd` | 8/8 | 174s | 339s | 539s | Pass |

This proved the hybrid split is structurally valid, but it also exposed a
measurement-specific inefficiency: `go test -list` was spending 149-188s per
`cmd/bd` shard just to discover test names. The workflow now uses the
build-tag-aware `scripts/ci/go-list-test-names` AST helper instead. Local
validation confirmed the helper exactly matched `go test -list '^Test'` for
`./cmd/bd` under `integration,gms_pure_go` and excludes `TestMain`.

Follow-up hybrid run with AST-based test discovery: 26597526345, commit
`4721974f3fa97889b6d34012c533b6a5c44bc012`.

| Shard group | Shard | List time | Go test time | Job wall clock | Result |
|---|---:|---:|---:|---:|---|
| Packages | 1/6 | 12s | 42s | 88s | Pass |
| Packages | 2/6 | 12s | 178s | 217s | Pass |
| Packages | 3/6 | 15s | 175s | 220s | Pass |
| Packages | 4/6 | 16s | 167s | 216s | Pass |
| Packages | 5/6 | 14s | 37s | 80s | Pass |
| Packages | 6/6 | 12s | 76s | 122s | Pass |
| `cmd/bd` | 1/8 | 16s | 486s | 536s | Pass |
| `cmd/bd` | 2/8 | 16s | 465s | 507s | Pass |
| `cmd/bd` | 3/8 | 15s | 474s | 518s | Pass |
| `cmd/bd` | 4/8 | 15s | 501s | 545s | Pass |
| `cmd/bd` | 5/8 | 16s | 488s | 531s | Pass |
| `cmd/bd` | 6/8 | 16s | 500s | 545s | Pass |
| `cmd/bd` | 7/8 | 18s | 548s | 597s | Pass |
| `cmd/bd` | 8/8 | 17s | 483s | 534s | Pass |

AST discovery removed the explicit list-time tax, but overall wall-clock did
not materially improve because `go test -list` had also warmed package
compilation. The next measurement should keep the package split and compare a
sixteen-way `cmd/bd` split. If the sixteen-way tail remains close to ten
minutes, the next optimization should be duration-weighted assignment or a
prebuilt shared test binary rather than more count-based shards.

Sixteen-way hybrid run: 26598339170, commit
`784e8a8d52eabd95d2816c46d41d11ca8e18ecf9`.

| Shard group | Shard | List time | Go test time | Job wall clock | Result |
|---|---:|---:|---:|---:|---|
| Packages | 1/6 | 13s | 41s | 86s | Pass |
| Packages | 2/6 | 13s | 175s | 221s | Pass |
| Packages | 3/6 | 11s | 183s | 221s | Pass |
| Packages | 4/6 | 11s | 168s | 207s | Pass |
| Packages | 5/6 | 15s | 38s | 81s | Pass |
| Packages | 6/6 | 12s | 64s | 108s | Pass |
| `cmd/bd` | 1/16 | 18s | 334s | 383s | Pass |
| `cmd/bd` | 2/16 | 14s | 473s | 517s | Pass |
| `cmd/bd` | 3/16 | 17s | 480s | 530s | Pass |
| `cmd/bd` | 4/16 | 14s | 503s | 546s | Pass |
| `cmd/bd` | 5/16 | 15s | 508s | 553s | Pass |
| `cmd/bd` | 6/16 | 15s | 480s | 524s | Pass |
| `cmd/bd` | 7/16 | 15s | 485s | 533s | Pass |
| `cmd/bd` | 8/16 | 18s | 476s | 522s | Pass |
| `cmd/bd` | 9/16 | 17s | 467s | 517s | Pass |
| `cmd/bd` | 10/16 | 17s | 380s | 428s | Pass |
| `cmd/bd` | 11/16 | 14s | 482s | 529s | Pass |
| `cmd/bd` | 12/16 | 18s | 497s | 547s | Pass |
| `cmd/bd` | 13/16 | 19s | 472s | 521s | Pass |
| `cmd/bd` | 14/16 | 16s | 481s | 528s | Pass |
| `cmd/bd` | 15/16 | 16s | 479s | 530s | Pass |
| `cmd/bd` | 16/16 | 19s | 474s | 523s | Pass |

The sixteen-way split reduced the runner-time `cmd/bd` tail only from 597s to
553s, while the overall workflow took about 14m22s because the wider matrix
queued. This is not enough improvement to justify more count-based sharding for
`main`.

JUnit artifacts showed the cause: many binary-subprocess tests were spending
about 140-144s in the first test that called a `go build` helper for that
shard. The subprocess test helpers now honor `BEADS_TEST_BD_BINARY` before
falling back to per-process builds. The next measurement is
`linux-integration-hybrid-prebuilt-sharded`, which prebuilds one `bd` binary
and reuses it across eight `cmd/bd` shards.

Prebuilt-binary hybrid run: 26599616086, commit
`4d186ad8024f4ab2d1315ff3d4c51da19429f42c`.

| Shard group | Shard | List/build time | Go test time | Job wall clock | Result |
|---|---:|---:|---:|---:|---|
| Prebuild | `bd` | 152s | n/a | 172s | Pass |
| Packages | 1/6 | 11s | 42s | 82s | Pass |
| Packages | 2/6 | 13s | 172s | 213s | Pass |
| Packages | 3/6 | 12s | 174s | 214s | Pass |
| Packages | 4/6 | 13s | 176s | 223s | Pass |
| Packages | 5/6 | 11s | 36s | 75s | Pass |
| Packages | 6/6 | 12s | 77s | 121s | Pass |
| `cmd/bd` | 1/8 | 15s | 333s | 380s | Pass |
| `cmd/bd` | 2/8 | 15s | 330s | 376s | Pass |
| `cmd/bd` | 3/8 | 18s | 331s | 380s | Pass |
| `cmd/bd` | 4/8 | 16s | 331s | 378s | Pass |
| `cmd/bd` | 5/8 | 16s | 330s | 386s | Pass |
| `cmd/bd` | 6/8 | 18s | 341s | 392s | Pass |
| `cmd/bd` | 7/8 | 16s | 344s | 394s | Pass |
| `cmd/bd` | 8/8 | 14s | 337s | 383s | Pass |

Repeat prebuilt-binary hybrid run: 26604010187, commit
`c0ca395d6f332d1ee6b22f5257c56aec296bd648`.

| Shard group | Shard | List/build time | Go test time | Job wall clock | Result |
|---|---:|---:|---:|---:|---|
| Prebuild | `bd` | 156s | n/a | 180s | Pass |
| Packages | 1/6 | 12s | 41s | 79s | Pass |
| Packages | 2/6 | 12s | 184s | 230s | Pass |
| Packages | 3/6 | 12s | 179s | 218s | Pass |
| Packages | 4/6 | 12s | 172s | 216s | Pass |
| Packages | 5/6 | 13s | 36s | 80s | Pass |
| Packages | 6/6 | 12s | 73s | 112s | Pass |
| `cmd/bd` | 1/8 | 16s | 345s | 400s | Pass |
| `cmd/bd` | 2/8 | 15s | 329s | 373s | Pass |
| `cmd/bd` | 3/8 | 19s | 259s | 308s | Pass |
| `cmd/bd` | 4/8 | 17s | 337s | 391s | Pass |
| `cmd/bd` | 5/8 | 15s | 340s | 394s | Pass |
| `cmd/bd` | 6/8 | 16s | 331s | 383s | Pass |
| `cmd/bd` | 7/8 | 16s | 326s | 372s | Pass |
| `cmd/bd` | 8/8 | 16s | 356s | 410s | Pass |

The repeat run passed and remained below the target: about 11m38s from dispatch
creation to completion, and about 10m41s from first job start to completion.
The `cmd/bd` tail was 410s, compared to 394s in the first prebuilt sample.
This prebuilt eight-way hybrid was promoted as the every-`main` Linux no-short
integration shape in `.github/workflows/main.yml` (#4211): six package shards
excluded `cmd/bd`, eight `cmd/bd` shards split by top-level test name, and all
shards consumed the `ci-build-artifacts` `bd-linux-gms-pure` binary. It was
retired in #7316 (2026-10-06); integration now runs as `bazel.yml`'s
`integration` lane, where Bazel compiles each test binary once and shards it.

## Package Gates

Package checks run in two places: the `Package Gate (MCP)` and
`Package Gate (npm)` jobs inside `pr.yml`'s Bazel call (PRs and merge groups,
required through `CI Gate / Required`), and `release.yml`'s release-only gates.

The wrappers are `scripts/ci/package-mcp.sh` and `scripts/ci/package-npm.sh`
(`make ci-package-mcp`, `make ci-package-npm`), added in #4211.
`scripts/ci/detect-package-gates.sh` runs each gate only when its package, gate
script, workflow or `Makefile` paths change; otherwise the job passes without
running the package checks. In rbe mode `remote` (same-repo PRs and merge
groups) the gates use a Bazel-built `bd` (`//cmd/bd:bd_for_tests`, packaged by
`scripts/ci/package-bazel-bd.sh`) through `BEADS_TEST_BD_BINARY`; in the other
modes (fork and Dependabot PRs among them) they `go build` it. The website
gate was removed with the website in 2026-07 (52aea3f7e).

### MCP Python Package

Build a candidate `bd` once and put it on `PATH`. Test only the `bd` binary
name, not the `beads` alias.

Wrapper command sequence:

```bash
go build -o "$tmpdir/bd" ./cmd/bd   # tags from .buildflags; or copy $BEADS_TEST_BD_BINARY
cd integrations/beads-mcp
uv sync --all-groups --locked
uv run ruff check src/beads_mcp tests
uv run mypy src/beads_mcp
uv run pytest -n "${BEADS_MCP_PYTEST_WORKERS:-8}" --durations=50
rm -rf dist && uv build
```

### npm Package

`npm-package` currently has no lockfile, so use `npm install` until a separate
packaging cleanup adds one. Build the native binary expected by
`npm-package/bin/bd.js`, and clean it up on exit by default.

Wrapper command sequence:

```bash
go build -tags gms_pure_go -o npm-package/bin/bd ./cmd/bd
cd npm-package
npm install
npm run test:all
npm pack --dry-run
```

The existing integration test already exercises a real `npm pack`; keep both
that real pack and the explicit dry-run file-list check.

The npm wrapper forces `CI=1` by default so `npm install` and package
installation tests do not download the latest published release in `postinstall`.
That keeps the gate focused on the candidate binary copied into
`npm-package/bin/bd`.

### Website

Removed 2026-07 (52aea3f7e): the Docusaurus site, `scripts/ci/website.sh`,
`make ci-website` and the website package gates were deleted when the docs
moved to Mintlify (`docs/`). Docs link checking is `docs-mintlify.yml`'s
`Mintlify broken-links (baseline-aware)` job, which is not part of
`CI Gate / Required`.

## Mandatory `testing.Short()` Cleanup

Done (#4211). `-short` used to do double duty: it suppressed true slow tests and
also acted as an implicit integration/e2e tier boundary. Now `testing.Short()`
only marks runtime, stress and large-fixture skips.

Plan:

1. Audit every `testing.Short()` use.
2. Keep `testing.Short()` only for runtime, stress, or large-fixture skips.
3. Move integration, e2e, API, Docker, and external dependency boundaries to
   explicit build tags, environment checks, or named wrappers.
4. Update `engdocs/TESTING.md` (done: its `testing.Short()` policy paragraph).

`scripts/check-testing-short.sh` holds the allowlist of approved timeout,
stress and large-fixture tests, function by function.

The cleanup also removed integration/e2e/API/Docker boundary skips from tagged
or environment-gated suites, promotes ADO/Linear round-trip and Dolt autostart
tests from `cgo`-only to `cgo && integration`, and renames the remaining
admin embedded tests to `TestEmbedded*` so the embedded shard runner owns them
explicitly. The allowlist is enforced by `make check-testing-short` (part of
`make check`) and, in CI, by `//scripts:go_sources_test`'s scan of the tree
under `bazel test //... --config=ci`; `//scripts:shell_scripts_test` tests the
checker itself.

## Release Policy

Release/tag workflows must independently re-run release-critical checks even
when `main` was green. Publishing should happen only after package-specific
checks pass.

- Reuse `scripts/ci/package-*` wrappers in release jobs.
- MCP release may upload `dist/*` produced by the same validated `uv build`.
- npm release publishes the wrapper package only; its `postinstall` downloads
  the platform archive from the GitHub release, so `publish-npm` waits for both
  GoReleaser jobs. The validation wrapper removes its temporary binary on exit.
- Keep privileged automation isolated and audited. Do not broaden normal
  validation to `pull_request_target`.

Release hardening (#4211) added release-only package gate jobs to
`.github/workflows/release.yml`: `Release Package Gate (MCP)` and
`Release Package Gate (npm)` (a website gate was removed with the website in
52aea3f7e). GoReleaser waits for both gates before publishing GitHub release
assets. PyPI publishing downloads the validated `beads-mcp` `dist/*` artifact
from the MCP gate instead of rebuilding it in the publish job. npm publishing
waits for the npm package gate and both Linux/Windows and macOS GitHub release
artifacts, so `postinstall` URLs are populated before the package is published.

## Implementation Order

Status of the 2026-05 plan. Steps 1 to 10 landed on `main` in #4211
(2026-05-29); the 2026-10 Bazel migration later replaced several of them.

1. `scripts/ci/*` wrappers, `scripts/ci/lib/timing.sh` and Make aliases: done.
   `pr-policy.sh` and `make ci-pr-policy` were removed in #7354; `pr-core.sh`
   and `pr-lint.sh` remain as local entry points (`ci-pr-lint` now runs nogo).
2. Wire workflows to wrappers: superseded. The Go tests run in `bazel.yml`
   lanes; no workflow calls `pr-core.sh`.
3. Linux `build` stage and artifact consumers: superseded (#7353); see Build
   Artifact Stage.
4. Manual measurement workflow and pinned `gotestsum`: done, then removed
   (#7354); see Measurement Workflow.
5. Package wrappers: done for MCP and npm; the website parts were removed in
   52aea3f7e, and the path-gated package jobs moved into `bazel.yml`.
6. `testing.Short()` audit and cleanup: done; see that section.
7. Promote measured suites to `main`: done, then superseded. `main`'s Linux
   tiers run in `bazel.yml` on push.
8. Release workflows reuse package wrappers before publishing: done, with two
   gates (MCP and npm).
9. Split workflows by tier/domain: done. `ci.yml` was replaced by `pr.yml`,
   `pr-risk.yml` and `main.yml`, alongside `release.yml` and `nightly.yml`;
   `bazel.yml` now carries the Linux test lanes, called from `pr.yml` and
   `nightly.yml` and run on its own push to `main`.
10. Aggregate required checks: done and enforced. `PR / CI Gate / Required` and
    `PR Risk / PR Risk Gate / Required` (renamed in #6939), backed by
    `.github/scripts/ci-gate.sh`, are required by the `beads main: required CI
    gates` ruleset since 2026-09-29.

## Deferred Decisions

- Branch protection: resolved 2026-09-29 (the ruleset requires both aggregate
  checks), and the ruleset's `merge_queue` rule followed on 2026-10-23. Still
  open: a ruleset `pull_request` rule that would require a review before a PR
  is queued (`CI_REQUIRED_CHECK_TOPOLOGY.md`, What runs on a merge group).
- Whether no-CGO should become a full all-package gate or remain focused (the
  `pure-Go and js/wasm` lane still runs a focused `cmd/bd` subset).
- Whether to restore coverage collection (none runs in CI since #7316), and
  with what thresholds.
- Sharding strategy for the macOS `main` job (integration and embedded are
  sharded Bazel lanes).
- npm lockfile policy for `npm-package`.
