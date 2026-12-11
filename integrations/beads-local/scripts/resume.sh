#!/usr/bin/env bash
# resume.sh NAME: pick a lost job up where it stopped. A job is "lost" in jobs.tsv when its machine answers, it is not
# running, and it never wrote its finish marker (the machine or the PC that started it restarted under it).
#   server (astra/grok): the old worktree's unfinished edits and its report draft are committed there as one "resume"
#     commit (same object store as the bare repo), and a new job NAME-r starts from that commit.
#   pc2: a new job NAME-r starts in the same worktree folder.
# Both get the original brief plus a resume note. Each job is resumed at most once (marker resumed/NAME); a second loss
# is left for the lead. Never stops or kills anything.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; cd "$BL_DATA" || exit 1
n=${1:?usage: resume.sh NAME}; mkdir -p resumed; P2=${BL_PC2_NAME:-pc2}; SJ=${BL_SERVER_JOBS:-jobs}
[ -f "resumed/$n" ] && { echo "resume: $n was resumed once already; left for the lead"; exit 0; }
case $n in *-r) echo "resume: $n is itself a resumed job; left for the lead"; exit 0;; esac
row=$(awk -F'\t' -v n="$n" '$4==n' jobs.tsv | tail -1); [ -n "$row" ] || { echo "resume: no job $n"; exit 1; }
IFS=$'\t' read -r _ mach kind _ act base brief state <<<"$row"
[ "$state" = lost ] || { echo "resume: $n is $state, not lost"; exit 0; }
[ -f "$brief" ] || { echo "resume: brief $brief is missing"; exit 1; }
nb=$(mktemp -d)/$(basename "$brief" .md)-resume.md
{ cat "$brief"; printf '\n## RESUME (the first run of this job stopped without finishing)\n'
  printf 'Before anything else: read git log and git status in your worktree, and any report draft under out/reports/.\n'
  printf 'Keep what is committed and what the resume commit holds; do not redo finished steps. Finish the remaining steps\n'
  printf 'and write the full report. Name what you found already done in one line at the top of the report.\n'; } > "$nb"
if [ "$mach" = "$P2" ]; then
  bash "$S/job.sh" start "$P2" "$n-r" "$act" "$base" "$nb"
else
  wt="~/$SJ/wt/$kind-$n"
  sha=$(ssh -i "$BL_SSH_KEY" -o BatchMode=yes "$BL_SERVER" "cd $wt 2>/dev/null || exit 3; git add -A -- . ':!node_modules' >/dev/null 2>&1; git add -f out/reports >/dev/null 2>&1; git -c user.name=bl-resume -c user.email=resume@local commit -q -m 'resume: unfinished work of $kind-$n kept for the resumed job' >/dev/null 2>&1; git rev-parse --short=9 HEAD") \
    || { echo "resume: cannot read the worktree of $kind-$n"; exit 1; }
  bash "$S/job.sh" start "$kind" "$n-r" "$act" "$sha" "$nb"
fi && touch "resumed/$n" && echo "resume: $n picked up as $n-r"
