#!/usr/bin/env bash
# publish-workflow.sh: when the workflow files live in a folder git ignores, nothing of them is on the project's remote.
# This commits the files named in BL_PUBLISH_FILES (paths and globs relative to BL_HOME, space separated: scripts,
# machine settings, registers, hand-over notes) to the branch BL_PUBLISH_BRANCH (its own history, no product code) and
# pushes it to BL_GIT_REMOTE. No worktree and no change to any checkout: built with a private index.
# Leave job briefs and collected job output out of the list (they can quote private work). Runs from the sync loop.
# Does nothing while BL_PUBLISH_FILES or BL_GIT_REMOTE is empty.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; cd "$BL_HOME" || exit 1
[ -n "${BL_PUBLISH_FILES:-}" ] && [ -n "${BL_GIT_REMOTE:-}" ] || { echo "workflow: publishing is not configured (BL_PUBLISH_FILES, BL_GIT_REMOTE)"; exit 0; }
BN=${BL_PUBLISH_BRANCH:-workflow-scripts}; B=refs/heads/$BN; export GIT_INDEX_FILE="$BL_DATA/.workflow.index"; rm -f "$GIT_INDEX_FILE"
files=$(ls $BL_PUBLISH_FILES 2>/dev/null)
# BL_PUBLISH_TRACKER_README=<path relative to BL_HOME>: a copy of the tracker folder's README.md is published under that name
if [ -n "${BL_PUBLISH_TRACKER_README:-}" ] && [ -f "$BL_TRACKER/README.md" ]; then cp "$BL_TRACKER/README.md" "$BL_PUBLISH_TRACKER_README" && files="$files $BL_PUBLISH_TRACKER_README"; fi
for f in $files; do [ -f "$f" ] && [ "$(wc -c < "$f")" -lt 2000000 ] || continue
  h=$(git hash-object -w --no-filters "$f") && git update-index --add --cacheinfo 100644,"$h","workflow/${f#${BL_PUBLISH_STRIP:-}}"; done
tree=$(git write-tree); parent=$(git rev-parse -q --verify $B)
[ -n "$parent" ] && [ "$(git rev-parse "$parent^{tree}")" = "$tree" ] && { echo "workflow: nothing new to publish"; exit 0; }
c=$(printf 'Workflow scripts, machine settings and registers as of %s\n%s\n' "$(date '+%d %b %H:%M')" "${BL_COMMIT_TRAILER:+$'\n'$BL_COMMIT_TRAILER}" | git commit-tree "$tree" ${parent:+-p $parent})
git update-ref $B "$c" && unset GIT_INDEX_FILE && git push -q "$BL_GIT_REMOTE" "$B" 2>&1 | tail -1; echo "workflow: published $(git rev-parse --short=8 $B) to $BN ($(git ls-tree -r --name-only $B | wc -l) files)"
