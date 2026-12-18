#!/bin/bash
# load-watch.sh [seconds]: waits, measures every machine itself, prints the report and a VERDICT, then exits so the lead
# session is told. The lead re-arms it after acting. VERDICT lines start with ASK (a machine has room: start jobs) or OK.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; cd "$BL_HOME" || exit 1; D=$BL_DATA; SC=${BL_SERVER_CORES:-8}
sleep "${1:-1200}"
if [ -f "$D/sync-loop.pid" ] && kill -0 "$(cat "$D/sync-loop.pid")" 2>/dev/null; then grep -E "COLLECTED|REFUSED|FAILED|GAVE UP|not reachable" "$D/sync-loop.log" | tail -12 | cut -c1-400; else echo "tracker link: the 3-minute sync loop is NOT running: start it (bash scripts/sync-loop.sh, in the background)"; bash "$S/sync.sh" 2>&1 | grep -E "tracker link|REFUSED|FAILED"; bash "$S/collect.sh" 2>/dev/null | cut -c1-400; fi
python "$S/reconcile.py" report 2>/dev/null | tail -4
python "$S/digest.py" 2>/dev/null
r=$(bash "$S/load-report.sh" 2>&1); echo "$r"
pc=$(echo "$r" | sed -n 's/^this PC .*: \([0-9]*\) .*/\1/p')
set -- $(echo "$r" | sed -n 's/^PC2 .*: \([0-9]*\) \([0-9]*\) \([0-9]*\) .*/\1 \3/p'); lc=${1:-x}; lj=${2:-x}
set -- $(echo "$r" | sed -n 's/^server .*ended: \([0-9.]*\) \([0-9]*\) \([0-9]*\) \([0-9]*\) .*/\1 \2 \3 \4/p'); sl=${1:-x}; sp=${2:-0}; sg=${3:-0}
q=$(grep -c . "$BL_OUT/land-queue.txt" 2>/dev/null); cutrun=$(ls "$BL_OUT/cut.lock" >/dev/null 2>&1 && echo yes || echo no)
ask=""
[ "$lc" = x ] && ask="$ask PC2 not reachable;"
[ "$lc" != x ] && { [ "$lj" -lt 5 ] || [ "$lc" -lt 40 ]; } && ask="$ask PC2 has room (cpu $lc%, $lj job processes): which jobs can go there now?;"
[ "$sl" = x ] && ask="$ask server not reachable;"
[ "$sl" != x ] && awk "BEGIN{exit !($sl < $SC / 2)}" && ask="$ask server has room (load $sl of $SC, $sp proofs, $sg Grok): which proofs, test runs, Grok or Astra jobs can go there now?;"
[ -n "$pc" ] && [ "$pc" -lt 55 ] && ask="$ask this PC has room (cpu $pc%): which idle session can take a job?;"
[ "${q:-0}" -gt 0 ] && [ "$cutrun" = no ] && ask="$ask $q branch(es) wait in the land queue and no cut is running: merge and cut?;"
if [ -n "$ask" ]; then echo "VERDICT: ASK:$ask What could have run in the last 20 minutes that did not?"; else echo "VERDICT: OK: every machine is in use, nothing waits to be merged."; fi
