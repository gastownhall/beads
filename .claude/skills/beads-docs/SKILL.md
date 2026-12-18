---
name: beads-docs
description: >-
  Write, simplify, review or verify the Beads README and user documentation.
  Use for the root README.md and all changes under docs/, including tutorials,
  agent guides, recovery procedures, CLI reference, diagrams and Mintlify navigation.
---

# Writing Beads documentation

When goals conflict, prioritize **correctness**, **clarity and transparency**,
**simplicity of use**, **completeness for the task**, **brevity**, then
**stylistic consistency**, in that order. A longer example earns its space
when it helps the reader understand the result and take the next step.

Before editing, name the reader, the task and the specific obstacle. Make
the smallest change that fixes it. Preserve working commands, explanations,
diagrams and the author's voice. Leave style preferences alone.

Treat the agreed version as the baseline. When asked to restore a section,
restore its actual text first, then apply only the requested exceptions.
Compare the result with that baseline and keep optional suggestions separate.

## Give each document a job

| Document | What the reader should get |
| --- | --- |
| Root README | Understand Beads, install it once and run `bd init` in their project. Keep the feature overview and everyday commands easy to scan. Link to the tutorial. |
| Homepage | Recognize the problem Beads solves and choose a starting point for a new project, an existing team or an agent. |
| Quick Start | See one blocked issue become ready in about five minutes. |
| Tour | Build on that success with a realistic example, one new concept at a time. |
| Agent guide | Find authorized work, claim it, leave a handoff, resume and recognize when to stop. |
| How-to guide | Complete one task and verify the result. |
| Concept page | Understand how a feature works and why it matters. |
| Reference | Look up exact syntax, defaults, output and exceptions independently. |
| Recovery guide | Recognize a failure, preserve work and recover safely. |
| Contributor docs | Find implementation details and development-only behavior in `engdocs/` and `AGENTS.md`. |

Use GitHub Markdown and repository-relative file links in the README.
Mintlify formatting, navigation and site link rules apply under `docs/`.

### Keep the README easy to scan

- Lead the README's Quick Start with `brew install beads`, then run plain
  `bd init` in the reader's project. Remind agents to install the CLI
  without cloning this repository. List Homebrew, npm and curl in that
  order under Installation.
- Open a feature section with what the reader can do in the pinned release.
  Put prerequisites and risks beside the simplest useful command. For
  example, explain that GitHub sync can publish local
  issues before showing `bd github sync --dry-run`.
- Link directly to setup, examples and limitations. Check the destination
  covers each useful detail you move. Fill gaps there or create a focused
  page. Keep implementation details and clearly labeled changes on `main`
  in `engdocs/`.

## 1. The canonical model

Beads is a dependency-aware issue graph with a workflow layer on top. Teach it
consistently and link to the canonical concept page —
**`docs/core-concepts/index.md`** — rather than re-explaining it.

| Concept | Role | Key idea |
|---|---|---|
| **bead** (issue) | the unit of work | one tracked item with a hash ID (`bd-a1b2`), type, status, priority; "bead" and "issue" name the same thing |
| **dependency** | ordering | `blocks` edges hide a bead from agents until its blockers close; `parent-child`, `related`, `discovered-from` organize without blocking |
| **ready work** | what `bd ready` computes | open beads with no open blockers, excluding in_progress, blocked, deferred, and hooked — the claimable frontier |
| **formula** | workflow source | a TOML/JSON file defining a DAG of steps; `bd cook` compiles it into a proto |
| **proto** | workflow template | a template epic (label `template`) with `{{variables}}`; not live work |
| **molecule** | instantiated workflow | real beads poured from a proto (`bd mol pour`); persistent |
| **wisp** | ephemeral molecule | same instantiation, transient lifecycle (`bd mol wisp`); purged by `bd purge` |
| **gate** | async wait | blocks a workflow step until closed — by a human, a timer, a GitHub run/PR, or a cross-rig bead |
| **sync** | cross-machine movement | Dolt push/pull over `refs/dolt/data` on the git remote; `.beads/issues.jsonl` is a passive export, never the database |
| **federation** | cross-repo sync | peer-to-peer sharing of beads across repos/organizations |

The pipeline worth internalizing: **formula → (cook) → proto → (pour) →
molecule** or **→ (wisp) → wisp**. Gates pause molecule steps; `bd ready`
surfaces the claimable steps; sync moves the whole graph between machines.

Storage facts that pages keep getting wrong: embedded mode (the default
`bd init`) stores data at `.beads/embeddeddolt/`; server mode
(`bd init --server`) uses `.beads/dolt/`. Never present `.beads/dolt/` as the
general data path.

**Cross-project vocabulary (beads ↔ Gas City).** Gas City (the sibling
project) shares the words molecule, formula, wisp, and gate, but the two doc
corpora use them differently: Gas City's docs treat molecule/wisp as v1
implementation detail (never a user concept), and a Gas City formula is an
orchestration method the orchestrator runs across agents. In beads,
molecule/wisp/proto ARE user concepts, and a formula is the TOML source you
cook into a proto. Never import Gas City's definitions into beads pages (or
vice versa); when a page must bridge the two projects, say explicitly which
project's sense is meant.

## 2. Required terminology

Use the left column; never the right (except as noted). The full
prose-vs-literal rename discipline is in
[references/terminology.md](references/terminology.md).

| Use this | Not this | Notes |
|---|---|---|
| **bead** / **issue** | "task", "ticket", "TODO item" as the unit's name | Both terms are correct and interchangeable; lead with *bead* when teaching identity, use *issue* when mirroring CLI output or flags (`bd create`, "issue types"). "task" is one issue *type*, never the generic unit. |
| **ready work** | "unblocked queue", "available tasks", "the ready set" as a formal term | Say what `bd ready` returns: open beads with no open blockers. |
| **proto** | "template" as a noun for the concept | `template` stays only as the literal label name protos carry. |
| **molecule** | "mol" in prose | `mol` is the command literal (`bd mol pour`); the concept is a molecule. |
| **formula** | conflating formula with molecule/proto | The formula is the *file*; cooking makes a proto; pouring makes live work. |
| **gate** | "barrier", "checkpoint", "lock" | Gates are async wait conditions with types (human, timer, gh:run, gh:pr, bead). |
| **sync** = Dolt push/pull | export/import as a sync workflow | `bd dolt push` / `bd dolt pull` over `refs/dolt/data`. `.beads/issues.jsonl` is a passive export for viewers and interchange. |
| **embedded mode** / **server mode** | "local mode", "daemon mode" for storage | Embedded is the default; data at `.beads/embeddeddolt/`. Server mode connects to `dolt sql-server`; data at `.beads/dolt/`. |
| **federation** | "multi-repo sync" as a distinct feature name | Federation is the peer-to-peer cross-repo sharing feature. |
| **hash ID** | "random ID", "UUID" | IDs like `bd-a1b2` are content-derived hashes sized adaptively to prevent collisions. |

## 3. Content stance

- **Motivate before you mechanize.** Lead a page with the problem it solves,
  then the solution, then the mechanics. Never open on vocabulary.
- **Give relevant version context.** Name the release when it changes a
  reader's decision, especially for experimental features and upgrades.
  Keep implementation history in `engdocs/` or the changelog.
- **Start with a reader's decision.** A developer directing two agents
  wants to know which task each can start. Show how closing the draft
  makes the review appear in `bd ready`. Give agents a direct path to
  the commands, expected results and reasons to stop.
- **Explain terms at first use.** Name the prerequisites and where to run
  the commands. Introduce Dolt as a database that keeps a history of
  changes. Assume readers are new to Beads.
- **Earn each extra step.** Use an example that needs only the tools the
  reader already has for the task. Drafting and reviewing a README teaches
  dependencies without setting up an API or database. If a default such as
  `bd init` fails, investigate the failure before teaching a workaround.
  Explain why any extra flag or prerequisite is necessary.
- **Teach through visible results.** In walkthroughs, show the simplest
  command and the relevant lines of real output in separate blocks.
  Explain what changed, how to recognize success and which output to reuse.
  Show normal prompts and expected warnings. For plain `bd init`, explain
  what each default means for the demo. Reserve shell variables, `--silent`
  and `--non-interactive` for automation examples.
- **Make the connection explicit.** If `bd create "Draft the README"` prints
  `beads-demo-331` and the review gets `beads-demo-998`, show
  `bd dep beads-demo-331 --blocks beads-demo-998`. Tell readers to use
  their own IDs. Show the queue before and after closing the draft.
- **Use comments to explain why.** In a short README example, keep the
  behavior the example demonstrates visible. Skip reminders about obvious
  substitutions. Verify the precise claim before promising a guarantee.
  A command can work without a Git repository and still call Git.
- **Give agents a concrete assignment.** In the tour, use Claude Code
  for examples that any shell-capable agent can follow. Show the terminal
  equivalent. Start with a specific assignment, then let agents choose.
  Give each session its own actor and file. Distinguish claims in one
  workspace from sharing history across clones by Dolt push and pull.
- **Describe the released product.** Beads is self-hosted. One person can
  direct several agents in a workspace. Teammates in separate clones see
  changes after syncing and can claim the same issue before then. Keep
  future hosted features out of current instructions.
- **Protect the reader's work.** Explain side effects before commands that
  write files, commit changes or modify a database. Prefer inspection and
  previews first. Distinguish sync, issue export and a restorable backup.
  Before a one-way migration, show how to back up and recover. Direct
  agents to stop at consent requests and present the options to the operator.

## 4. Information architecture

Navigation lives in `docs/docs.json`: Getting Started, Core Concepts,
Architecture, Workflows, Recovery, Multi-Agent, Integrations, Community, and
Reference — with the generated CLI Reference nested inside Reference as a
collapsed sub-group.

- **Every section has an index/Overview page** that introduces the section in
  a sentence or two, then lists every child page with a one-line accurate
  summary and link.
- One page, one purpose. A page that tries to teach *and* specify does
  neither — split it and cross-link.
- Concept material is unified on `core-concepts/index`; don't re-derive the
  model on other pages — link to it.
- The repository map belongs in the README, not in `docs/`.

## 5. Reduce reader effort

Give direct arrivals enough context to start. A reference example should
work without variables or setup hidden in another exercise. Keep essential
caveats beside the action they affect.

Choose the format that makes the task easiest to follow.
- A relationship or sequence → a **diagram** (mermaid renders natively;
  richer diagrams follow the Excalidraw pipeline — see §7).
- Parallel options/fields/comparisons → a **table**.
- CLI walkthrough → separate command and output blocks. Put explanations
  outside copyable commands so interactive shells can run them as shown.
- Edge cases and deep mechanics → an `<Accordion>`, or a reference page.
  Keep the 80% case on the page.

Cut throat-clearing, repetition and unsupported guarantees. Before removing
a detail, check that the linked destination covers it for the same release.

For a [simplification pass](references/simplification.md), check for lost
information and verify claims against the pinned release.

## 6. Emphasis and formatting

- **Bold** *names a term*, on first mention only. *Italic* marks a property
  or contrast. ~1–2 marks per paragraph; never re-emphasize a term already
  introduced; never give one phrase both treatments.
- No body `# H1` — the frontmatter `title` is the H1. Use `##`/`###`.
- Links are root-relative and extensionless (`/getting-started/quickstart`).
  Links out of the site (engdocs/, repo files) use full GitHub URLs.
- Mintlify parses `.md` as MDX: no HTML comments (`{/* … */}` instead), and
  angle-bracket placeholders like `<id>` must stay inside backticks or code
  fences.
- Mintlify components (`<Note>`, `<Tip>`, `<Warning>`, `<Accordion>`)
  sparingly — they lose force with repetition.

## 7. Diagrams

Mermaid fences render natively — prefer them for graphs and flows. For richer
diagrams use the Excalidraw pipeline: author the `.excalidraw` source under
`docs/diagrams/excalidraw/`, render with `make diagrams-excalidraw` (source
and rendered `.svg` are both committed), embed as
`/diagrams/excalidraw-rendered/<name>.svg` with descriptive alt text, and
keep labels short (a two-line "Name / role" beats a sentence crammed in a
box). Two non-negotiables:

- **Rasterize and look at every rendered diagram** — text overflow and layout
  problems are invisible in a text diff.
- **Diagrams and images cannot be reviewed in a diff.** Render them and get
  the maintainer's approval before committing.

## 8. Generated content is edited at its source

Never hand-edit a generated file. The generated surfaces are:

- `docs/cli-reference/*.md` and the CLI Reference pages array inside
  `docs/docs.json` — bd emits vendor-neutral pages (`bd help --docs-root`,
  from the Cobra command strings in `cmd/bd/*.go`) into an uncommitted
  staging tree, and `tools/docsmint` post-processes them into the committed
  Mintlify form. bd itself never emits Mintlify (or any site-generator)
  specifics; that lives in docsmint.
- `docs/CLI_REFERENCE.md` — the single-file reference, emitted directly by
  `bd help --docs-root`.

To change wording in any of them, edit the Go source (`Short:`, `Long:`,
`Example:` strings) and run `./scripts/generate-cli-docs.sh` (which runs both
stages). To change the Mintlify page form itself (comment markers, link
style, nav), edit `tools/docsmint` and its tests. The drift gates
(`generate-cli-docs.sh --check`, `scripts/check-cli-docs-drift.sh` in PR CI,
and the docs-autofix bot) fail or auto-fix any hand edit.

**The docs describe the pinned release, not main.** `docs/cli-docs.pin`
names the release tag the whole docs corpus targets; the pipeline builds bd
from that tag and validates against it, so a Go-source edit on main shows up
in the committed docs only after the pin is bumped (at release time,
followed by a regeneration). Hand-written pages follow the same policy:
document what the pinned release does, never main-only features. See
`engdocs/decisions/2026-07-17-docs-release-pin.md`.

Apply the same release check to the README. Verify behavior with the
pinned binary or tagged source, including prerequisites and failure modes.
When labeling a release as latest, compare the pin with GitHub Releases
using `gh api repos/gastownhall/beads/releases/latest --jq .tag_name`.
The README, homepage and standalone CLI reference must name the release
they cover. Check that the shared release banner appears on every rendered
docs page, including CLI pages and review previews. Flag any discrepancy.
If a fix landed after the release, show the working release syntax and
any risk to the reader. Keep the fix history in `engdocs/`.

## 9. Verify before you call it done

Run the gates in [references/verification.md](references/verification.md).
The short list: `bazel test //test/docsync:docsync_test --config=ci`
(nav↔file sync + link conventions),
`./scripts/generate-cli-docs.sh --check` (generated docs fresh),
`./scripts/check-doc-freshness.sh` (Last reviewed markers), and a live
preview with `make docs-dev` (or `./mint.sh dev`) at `localhost:3000`.

For onboarding changes, run the published commands with an embedded-capable
build of the pinned release in a disposable repository with an isolated
home. Use an interactive terminal to verify prompts. Replace example IDs
with the IDs the CLI prints. Check the assignments and queue
after each transition and reopen the project in a fresh shell. Compare
the original and revised pages with a reader or agent given only the
task and docs. Record the first hesitation, undefined terms, commands
to the first useful result and any intervention. Report installation,
human trials and scripted checks separately. For repeatable CI checks,
exercise the published examples and assert the promised results. A zero
exit status alone can miss a reversed dependency.

When you **move or remove a page**: add a redirect to the `redirects` array
in `docs/docs.json`, rewrite inbound links repo-wide (README, engdocs/,
examples/, npm-package/, plugin resources — grep, don't guess), and check
whether `bd` prints the old path (if so, fix the Go source and regenerate —
never a pointer stub; decision 6 covers old routes with redirects).

## 10. Review and commit discipline

- Check the diff against the agreed baseline for unrelated edits. For a
  rendered review, offer a clean view and a comparison with additions and
  deletions clearly marked. Keep section numbers stable across revisions
  and link directly to changed sections. Keep review numbers out of the
  published text.
- **Author → the maintainer reviews → commit on explicit approval.** This
  matters most for diagrams and images, which can't be reviewed in a text
  diff.
- Group commits by audience: user docs (`docs/`) separate from contributor
  docs (`engdocs/`, `AGENTS.md`) separate from generator/Go changes.
- Track docs work as bd issues per `AGENTS.md`.
