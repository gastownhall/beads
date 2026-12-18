#!/usr/bin/env bash
# side-checks.sh JOB BRANCH SHA ACTION — after a development job ends, queue a review and a test job on its branch (owner 9 Dec:
# "use grok and Codex for the testing and review that works in parallel, but does not stop or delay the original development").
# Both are layer=check briefs: no touches, no prerequisites, report only (no commits to the branch), so nothing waits for them.
# Builders: BL_REVIEW_BUILDER (default grok) and BL_TEST_BUILDER (default astra). Their findings go to the lead in the report;
# the lead turns real ones into fix jobs for the original builder. Kinds that get side checks: BL_SIDE_CHECK_KINDS.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"
JOB=$1; BR=$2; SHA=$3; ACT=${4:-${BL_ACTION_PREFIX:-A}142}
JACT=$(python "$S/landqueue.py" is-build-job "$JOB" 2>/dev/null) || exit 0
[ -z "$4" ] && [ -n "$JACT" ] && ACT=$JACT
Q="${BL_QUEUE:-$BL_DATA/job-queue}"; mkdir -p "$Q"; n=$(printf '%s' "$JOB" | sed 's/[^A-Za-z0-9._-]/-/g' | cut -c1-40)
[ -e "$Q/started/80-rv-$n.md" ] || [ -e "$Q/80-rv-$n.md" ] || cat > "$Q/80-rv-$n.md" <<EOF
<!-- queue: layer=check builder=${BL_REVIEW_BUILDER:-grok} name=rv-$n action=$ACT size=S why="parallel review of $JOB" base=$BR -->
# Review of $JOB (branch $BR at $SHA): report only, change nothing, commit nothing
Read the job's diff against its base (git log and git diff of the commits on this branch that are not on the build line).
Check: correctness bugs with a concrete failing case; logic duplicated instead of reused (name the existing function and file);
code outside its owner module (tools/ownership.json); a weakened or deleted test; anything that changes behaviour the job said it
would not change. Rank findings by severity; for each give file:line, the failing case and the one-line fix. Say "no findings" if none.
Write the report as your final answer. Do not edit files.
EOF
# a second-PC test job gets the branch as a small git bundle (that machine cannot reach the job server or GitHub by itself):
# commits since BL_PC2_SYNC_BASE (a commit its repos already hold), copied to its jobs folder
GETCODE=
if [ "${BL_TEST_BUILDER:-}" = "${BL_PC2_NAME:-pc2}" ] && [ -n "${BL_PC2_SYNC_BASE:-}" ] && git -C "$BL_HOME" rev-parse -q --verify "refs/remotes/server/$JOB" >/dev/null; then
  b=$BL_DATA/collected/$JOB/$n.bundle; git -C "$BL_HOME" bundle create "$b" "refs/remotes/server/$JOB" "^$BL_PC2_SYNC_BASE" >/dev/null 2>&1     && bash "$BL_ROOT/remote/push.sh" "$b" "$(bl_remote pc2 BL_JOBS | tr / '\134')" >/dev/null 2>&1     && GETCODE="git fetch $(bl_remote pc2 BL_JOBS)/$n.bundle refs/remotes/server/$JOB, then git checkout -f --detach FETCH_HEAD"
fi
# second-PC test folders (BL_TEST_FOLDERS, space separated): each test job gets the next one in turn
TW=; if [ -n "${BL_TEST_FOLDERS:-}" ]; then set -- $BL_TEST_FOLDERS; k=$(( $(ls "$Q"/81-ts-* "$Q"/started/81-ts-* 2>/dev/null | wc -l) % $# + 1 )); TW=${!k}; fi
[ -e "$Q/started/81-ts-$n.md" ] || [ -e "$Q/81-ts-$n.md" ] || cat > "$Q/81-ts-$n.md" <<EOF
<!-- queue: layer=check builder=${BL_TEST_BUILDER:-astra} name=ts-$n action=$ACT size=S why="parallel tests of $JOB" base=$BR${TW:+ wt=$TW}${BL_TEST_MODEL:+ model=$BL_TEST_MODEL} -->
# Tests for $JOB (branch $BR at $SHA): run and probe, report only, commit nothing
First make this folder the branch under test: ${GETCODE:-git fetch origin $BR and git checkout -f --detach FETCH_HEAD} (the folder may hold
another job's files; never commit or push from it). Run the type check and the tests that cover the files this branch changed (out/affected-tests.sh or the project's test runner on
them). Then try to break the change: write throwaway probes on made-up data in a scratch folder (not in the repo) for edge cases the
job's own tests miss. Report: commands run with pass/fail counts, each failure or broken case with the steps to reproduce, and tests
you think should be added (name, what it checks). Do not edit or commit files in the repo.
EOF
echo "side checks queued for $JOB: rv-$n (${BL_REVIEW_BUILDER:-grok}), ts-$n (${BL_TEST_BUILDER:-astra})"
