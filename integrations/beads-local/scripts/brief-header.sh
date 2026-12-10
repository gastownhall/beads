#!/usr/bin/env bash
# brief-header.sh MACHINE: prints the "Paths on this computer" block for the top of a job brief.
d=$(cd "$(dirname "$0")" && pwd); . "$d/paths.sh"; f=$BL_CONFIG/machines/$1.env; [ -f "$f" ] || { echo "no $f" >&2; exit 2; }
echo "Paths on this computer (use these names in commands; never write a path of your own into a script, test or report: read the name from the environment, falling back to the file \$${BL_HEADER_JOBS_NAME:-BL_JOBS}/paths.env):"
# BL_HEADER_HIDE: a regex of setting names left out of the block (e.g. names the workers' own paths.env does not use)
grep -vE '^(HOSTNAMES=|#|[A-Z0-9_]+=$)' "$f" | { if [ -n "${BL_HEADER_HIDE:-}" ]; then grep -vE "^(${BL_HEADER_HIDE})"; else cat; fi; } | sed 's/^/  /'
[ "${2:-}" = astra ] && exit 0   # astra-kind jobs: the launcher claims and comments (run-astra.sh NAME BASE <action>); no tracker reads in the brief
T=$(sed -n 's/^BL_TRACKER=//p' "$f" | tr -d '
'); K="${BL_ACTION_PREFIX:-A}<n>"; case $1 in pc2) B=$T/bd.cmd;; server) B=$T/bd;; *) B=$BL_BD;; esac
echo "Tracker (live status of every action; BEADS_ACTOR is already set to your job name by the launcher: do not change it; if it is empty set it to the job name in your brief): $B show $K to read your action and its comments; $B update $K --claim when you start; $B comments add $K \"branch <b> commit <sha>: <what changed>\" at each commit; $B close $K --reason \"branch <b> sha <sha>; <proof> green\" only if the brief says the job finishes the action; $B create --title \"...\" -d \"...\" for a problem you found and did not fix. Every failure you meet gets a comment or an issue, never silence."
[ "$1" = this-pc ] || echo "  (On this computer the tracker is a link: reads come from a copy a few minutes old, writes are applied at the next sync round; results in the tracker folder's results.log.)"
