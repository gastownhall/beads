---
name: beads-docs
description: Make minimal, release-accurate updates to the Beads README and existing documentation.
---

# Updating Beads documentation

1. Start with the existing text on `main` or the baseline the user chose.
   Preserve approved edits. If the user asks for a restoration, restore the
   actual text first and check it against that baseline.
2. Change a passage only to correct a verified error, supply a missing
   explanation needed to use it, or identify the release it covers.
   If you cannot name the problem, leave it alone.
3. Keep the author's wording, order, headings, diagrams, examples and useful
   comments. Fix the specific line. Leave surrounding prose and formatting
   alone. Do not reorganize, reflow, shorten or expand a page for style.
4. Check GitHub's latest stable release against `docs/cli-docs.pin`.
   Verify claims against that release's binary or tagged source. Keep
   unreleased behavior out of user instructions. Check the release label
   on the README, standalone reference and every page via the site banner.
   Regenerate CLI pages with `./scripts/generate-cli-docs.sh`.
5. Run changed examples in a disposable project. Keep working commands
   simple. Show the command, prompts and relevant output. Reuse the
   printed ID or value in the next command. Never tell readers to copy it,
   substitute their own or expect a different ID. Skip prose and comments
   that repeat what the example shows. Explain non-obvious choices such as
   dependency order, prerequisites and irreversible effects.
6. Keep maintainer notes out of rendered guides. Preserve CI-required
   `Last reviewed` and `Freshness source` lines inside a multiline MDX
   comment (`{/*` and `*/}` on separate lines). Check the rendered page.
7. When you find a stale instruction or stray note, search the docs for
   other occurrences. Verify scripts and file paths against the release
   tag, even in plain text. Remove obsolete steps and recommendations
   that depend on them. Leave the surrounding guide intact.
8. Before removing a page or heading, check incoming links, including
   URLs printed by older releases of `bd`. Keep those destinations working
   with a short pointer to the current guide when content moves.
9. Compare the final diff with the baseline, including removed lines.
   Check every changed page, including new ones, for redundant instructions.
   Undo unrelated edits. Check links and rendered pages, run
   `make check-docs` and report anything you could not verify.
