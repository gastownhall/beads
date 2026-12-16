# 0001. Publish and verify the Beads 1.4 docs

Status: Active. Reviewed 2026-12-16 on
the branch [docs/1.4-upgrade-and-first-workflow](https://github.com/gastownhall/beads/tree/docs/1.4-upgrade-and-first-workflow). [PR #8811](https://github.com/gastownhall/beads/pull/8811)
was open. The base was `4c21ddec8` on `main`.

Readers should be able to identify their release, finish a small dependency
workflow and upgrade without losing access to their work. The evidence
below covers the branch. Publication has its own check.

## Verified on the branch

| Goal | Evidence |
| --- | --- |
| Match the latest stable CLI | [v1.4.0](https://github.com/gastownhall/beads/releases/tag/v1.4.0) matched `docs/cli-docs.pin`. Commit `873d02092` regenerated the reference. `scripts/generate-cli-docs.sh --check` passed. |
| Make the version visible | [README](../../README.md), [Mintlify banner](../../docs/docs.json), [homepage](../../docs/index.md) and [release checklist](../../RELEASING.md). The preview showed the banner on 35 pages, including [bd versions](../../docs/cli-reference/versions.md). |
| Put the reader's first result first | The README and [Quick Start](../../docs/getting-started/quickstart.md) use a README draft and review. Both examples ran on Linux with the 1.4.0 release binary. Only the draft was ready, claiming set `in_progress`, and closing it exposed the same review ID in a fresh shell. |
| Let agents resume safely | [Agent workflow](../../docs/getting-started/agents.md). Verified the claim, appended note, resumed issue, close and discovered task. The guide tells agents to stop on migration refusals. |
| Make first setup and team sync safe | [Installation](../../docs/getting-started/installation.md), [IDE setup](../../docs/getting-started/ide-setup.md) and [sync](../../docs/getting-started/sync-setup.md). Checked Claude and Codex recipes, bootstrapped a second clone, pushed a closure back and tested explicit remote setup in a third workspace. `5dc79b460` credits [#7393](https://github.com/gastownhall/beads/pull/7393). |
| Protect upgrades and explain the read outage | [Upgrading](../../docs/getting-started/upgrading.md), [recovery](../../docs/recovery/upgrade.md) and [legacy upgrades](../../docs/recovery/legacy-upgrades.md). Verified 1.3.4 refusal under 1.4.0, v66 to v74, cold restore and adoption via a local Dolt remote. [#7285](https://github.com/gastownhall/beads/issues/7285) covers the older shared-server distinction. |
| Demonstrate the release features | [Label rename](../../docs/core-concepts/labels.md), [metadata counts](../../docs/core-concepts/metadata.md) and [comment tails](../../docs/core-concepts/issues.md) exercised with the release binary. [Dolt](../../docs/architecture/dolt.md) distinguishes refused connections from timeouts. |
| Remove misleading reference advice | [FAQ](../../docs/reference/faq.md), [configuration](../../docs/reference/configuration.md), [troubleshooting](../../docs/reference/troubleshooting.md) and [merge conflicts](../../docs/recovery/merge-conflicts.md). Reproduced the missing-metadata problem and unsupported export check. Verified manual backup sync. Moved development details to [CLI compatibility](../cli-compatibility.md). |

## Getting Started issue review

- [#7285](https://github.com/gastownhall/beads/issues/7285) and
  [#6572](https://github.com/gastownhall/beads/issues/6572) concern reads
  before migration. The guide distinguishes the older case and explains
  the 1.4.0 outage. Product messages need separate review.
- [#6687](https://github.com/gastownhall/beads/issues/6687) and
  [#7385](https://github.com/gastownhall/beads/issues/7385) concern adoption
  and initial setup. Reserve bootstrap for fresh clones. The manual path
  uses a verified remote and works in embedded mode.
- [#8709](https://github.com/gastownhall/beads/issues/8709) concerns a
  missing export directory. Use an independent database backup before
  upgrading. [#8744](https://github.com/gastownhall/beads/pull/8744)
  addresses export behavior.

## Open for publication

1. **Review and land #8811.** Check CI on the current head and get maintainer
   review. Confirm the resolution of #7285 after merge.
2. **Verify publication after merge.** Mintlify publishes from `main`.
   On 2026-12-15 the [live homepage](https://beads.gascity.com/) still said
   1.3.4. Confirm [the tour](https://beads.gascity.com/getting-started/tour),
   [agent handoff](https://beads.gascity.com/getting-started/agents) and
   [bd versions](https://beads.gascity.com/cli-reference/versions) load.
   Check the release links and run the example through the second `bd ready`.

## Separate follow-ups

- **Executable examples.** [#8812](https://github.com/gastownhall/beads/issues/8812)
  owns the README and Quick Start CI checks. Use the embedded-capable release,
  verify the same review ID in a fresh shell and prove a reversed dependency
  fails. Consider repeating it in ten clean repositories.
- **Release drift.** The release checklist is manual. Consider comparing GitHub
  Latest with the pin, README, banner, homepage and deployed site. Replay
  the 1.3.4 to 1.4.0 mismatch and exclude prereleases.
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
