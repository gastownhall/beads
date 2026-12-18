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
   simple. In a walkthrough, show the command, relevant output and how the
   next command uses it. Keep prompts visible. Explain any necessary extra
   flag or prerequisite and warn before irreversible actions.
6. Compare the final diff with the baseline, including removed lines.
   Undo unrelated edits. Check links and rendered pages, run
   `make check-docs` and report anything you could not verify.
