# 0001. Publish and verify the Beads 1.4 docs

Status: Branch work complete in [PR #8811](https://github.com/gastownhall/beads/pull/8811).
Active until the published site is verified.

Readers should be able to identify their release, finish a small dependency
workflow and upgrade without losing access to their work. The evidence
below covers the branch. Publication has its own check.

## Verified on the branch

| Goal | Evidence |
| --- | --- |
| Match the latest stable CLI | [v1.4.0](https://github.com/gastownhall/beads/releases/tag/v1.4.0) matched `docs/cli-docs.pin`. Commit `873d02092` regenerated the reference. `scripts/generate-cli-docs.sh --check` passed. |
| Make the version visible | [README](../../README.md), [Mintlify banner](../../docs/docs.json), [homepage](../../docs/index.md) and [release checklist](../../RELEASING.md). The preview showed the banner on 35 pages, including [bd versions](../../docs/cli-reference/versions.md). |
| Keep installation short | The README installs the CLI once and runs `bd init` in the reader's own project. The installer verified the 1.4.0 archive checksum on Linux. Plain initialization created an embedded database. The Codex, Claude Code and Factory setup commands worked. |
| Demonstrate dependencies | The [Quick Start](../../docs/getting-started/quickstart.md) uses a README draft and review. Only the draft was ready, claiming set `in_progress`, and closing it exposed the same review ID in a fresh shell. |
| Let agents resume safely | [Agent workflow](../../docs/getting-started/agents.md). Verified the claim, appended note, resumed issue, close and discovered task. The guide tells agents to stop on migration refusals. |
| Make first setup and team sync safe | [Installation](../../docs/getting-started/installation.md), [IDE setup](../../docs/getting-started/ide-setup.md) and [sync](../../docs/getting-started/sync-setup.md). Checked Claude and Codex recipes, bootstrapped a second clone, pushed a closure back and tested explicit remote setup in a third workspace. `5dc79b460` credits [#7393](https://github.com/gastownhall/beads/pull/7393). |
| Protect upgrades and explain the read outage | [Upgrading](../../docs/getting-started/upgrading.md), [recovery](../../docs/recovery/upgrade.md) and [legacy upgrades](../../docs/recovery/legacy-upgrades.md). Verified 1.3.4 refusal under 1.4.0, v66 to v74, cold restore and adoption via a local Dolt remote. [#7285](https://github.com/gastownhall/beads/issues/7285) covers the older shared-server distinction. |
| Demonstrate the release features | [Label rename](../../docs/core-concepts/labels.md), [metadata counts](../../docs/core-concepts/metadata.md) and [comment tails](../../docs/core-concepts/issues.md) exercised with the release binary. [Dolt](../../docs/architecture/dolt.md) distinguishes refused connections from timeouts. |
| Remove misleading reference advice | [FAQ](../../docs/reference/faq.md), [configuration](../../docs/reference/configuration.md), [troubleshooting](../../docs/reference/troubleshooting.md) and [merge conflicts](../../docs/recovery/merge-conflicts.md). Reproduced the missing-metadata problem and unsupported export check. Verified manual backup sync. Moved development details to [CLI compatibility](../cli-compatibility.md). |

## Getting Started issue review

- [#7285](https://github.com/gastownhall/beads/issues/7285) and
  [#6572](https://github.com/gastownhall/beads/issues/6572) concern reads
  before migration. The guide distinguishes the older case and explains
  the 1.4.0 outage. The CLI messages are a separate product issue.
- [#6687](https://github.com/gastownhall/beads/issues/6687) and
  [#7385](https://github.com/gastownhall/beads/issues/7385) concern adoption
  and initial setup. Reserve bootstrap for fresh clones. The manual path
  uses a verified remote and works in embedded mode.
- [#8709](https://github.com/gastownhall/beads/issues/8709) concerns a
  missing export directory. Use an independent database backup before
  upgrading. [#8744](https://github.com/gastownhall/beads/pull/8744)
  tracks the separate export fix.

## After publication

Mintlify publishes from `main`. On 2026-12-16 the [live homepage](https://beads.gascity.com/)
and the pin on `main` still said 1.3.4. The [live Quick Start](https://beads.gascity.com/getting-started/quickstart)
still used `bd dep add bd-2 bd-1`. Three new routes returned 404.
Confirm [the tour](https://beads.gascity.com/getting-started/tour),
[agent handoff](https://beads.gascity.com/getting-started/agents) and
[bd versions](https://beads.gascity.com/cli-reference/versions) load.
Check the banner and release links against GitHub Latest. Run the
published example through the second `bd ready`.

## Separate follow-ups

- **Executable examples.** [#8812](https://github.com/gastownhall/beads/issues/8812)
  owns the README setup and Quick Start CI checks. Verify initialization
  for the README and the dependency sequence for the guide. Run both with
  an embedded-capable release binary, locally and in CI. The docs build
  in `scripts/resolve-docs-bd.sh` uses `CGO_ENABLED=0`.
  Its 1.4.0 binary failed at `bd init` in a disposable repository. The
  release binary passed. Verify the same review ID in a fresh shell and
  prove a reversed dependency fails. Consider ten clean repositories.
- **Release drift.** The release checklist is manual. Consider comparing GitHub
  Latest with the pin, README, banner, homepage and deployed site. Replay
  the 1.3.4 to 1.4.0 mismatch and exclude prereleases.
- **At the next pin**, revisit the export and blocked-flag tests in the
  [release decision](../decisions/2026-07-17-docs-release-pin.md#implementation-review-2026-12-16).
  Remove source-only notes when the release and tests agree.
- **Migration help.** `cmd/bd/migrate.go` and
  [generated help](../../docs/cli-reference/migrate.md) overstate old-client
  lockout. Correct the source for a future release and regenerate at cutover.
- **Deployment coverage.** Shared and proxied servers, upstream latency,
  macOS, Windows, Gas City and third-party services were outside this PR's
  Linux rehearsal. Verify those paths before claiming end-to-end coverage.
  Revisit the HTTP integration reference against the next stable release.

The [learning plan](0002-learning-beads.md) tracks the remaining editorial
and usability work. The release draft's count of 300+ older schemas remains
unverified. The [historical catalog](../../scripts/migration-test/catalog/README.md)
counts releases, which cannot establish that figure.
