---
name: bd-contribute
description: >
  Contribute to the gastownhall/beads repository itself: charter boundaries,
  Bazel gates, layering, PR hygiene, and agent contributor rules. Use when
  implementing fixes or features in this codebase.
---

# Contributing to beads (this repository)

Read `CONTRIBUTING.md`, `engdocs/PROJECT_CHARTER.md`, and `AGENTS.md` before
expanding surface area. GitHub Issues is the public tracker; small
self-explanatory changes may go straight to a PR.

## Charter (do not violate)

Beads owns **issue tracking primitives** (issues, deps, readiness, labels,
comments, sync of beads data). Prefer, in order:

1. Issue metadata over new schema fields
2. A flag on an existing command over a new command
3. An integration or plugin over core
4. Leave orchestration policy to the orchestration layer

Do not turn beads into a storage engine. Talk to storage through the driver
interface; do not add beads-side flocks, engine introspection, or
driver-leaking public types. See the charter for the narrow
`databaseLocked` exception.

## Layering

`schema → internal/storage/issueops → cmd/bd`

One layer per PR; stack when a fix spans layers
(`CONTRIBUTING_PR_GUIDELINES.md`). Add primitives at the lowest layer first.

## Build, test, lint (Bazel is the gate)

```bash
# Contributors: anonymous read-only remote cache
echo 'build --config=fork-cache' >> .bazelrc.local

make test          # bazel test //... --config=ci (nogo, gofmt, guards, unit)
make ci-pr-lint    # nogo native + windows/darwin
make check-docs    # when docs/ or linked markdown changes
make bazel-sync    # after adding/removing/renaming Go files or changing go.mod
make install       # install bd to ~/.local/bin (canonical)
```

Agents iterate with Bazel filters and only count a run when the log shows
`--- PASS: TestName` (not skip-only). Do **not** use raw `go build` /
`go install` / untagged `go run` for `bd` — use `make install`, `./bd`, or
`go run -tags gms_pure_go ./cmd/bd ...`.

Never pollute a production database with test issues: `t.TempDir()` or a
disposable directory.

## Agent contribution rules

- Before implementing or opening a PR, run
  `scripts/pr-preflight.sh --search "<topic>" --repo gastownhall/beads`.
- If an open contributor PR already covers the topic: review and build on it;
  preserve tests; attribute with `Co-authored-by:`; never silent-supersede.
- Evidence must be end-to-end capable; "unit tests pass" alone is weak.
- Conventional Commits: `type(scope): summary`.
- Non-interactive shells: `cp -f` / `mv -f` / `rm -f`; never `bd edit`
  (use `bd update ... --description=-` etc.).
- CLI output: no emoji status icons; use `○ ◐ ● ✓ ❄` and `P0`–`P4` labels.

## Docs

- User docs live in `docs/` (Mintlify) — follow `.claude/skills/beads-docs`.
- Contributor/internals docs live in `engdocs/` with exact relative links.
- Update user-facing behavior docs in the same PR when behavior changes.

## Local smoke (disposable dir)

```bash
tmpdir=$(mktemp -d)
cd "$tmpdir" && git init && bd init --prefix test
bd create "Smoke" -p 1 -t task
bd ready
```
