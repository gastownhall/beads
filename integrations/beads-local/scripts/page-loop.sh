#!/usr/bin/env bash
# page-loop.sh: redraw the actions page every BL_PAGE_EVERY seconds (default 60) from local files only, so the lead's changes
# (register, plan, land queue, tracker snapshot) show within a minute instead of at the end of a sync round (4-7 min on 10 Dec).
# One copy only (pid file page-loop.pid in BL_DATA). Started by the lead; the sync loop starts it if it is not running (to do).
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; cd "$BL_DATA" || exit 1
[ -f page-loop.pid ] && kill -0 "$(cat page-loop.pid)" 2>/dev/null && { echo "page-loop: already running (pid $(cat page-loop.pid))"; exit 0; }
echo $$ > page-loop.pid
while :; do
  # the page's buttons post to the answer listener: bring it back within a minute if it is down (owner 10 Dec: "not sent")
  { [ -f answer-listener.pid ] && kill -0 "$(cat answer-listener.pid)" 2>/dev/null; } || { nohup python "$BL_ROOT/scripts/answer-listener.py" < /dev/null >> answer-listener.log 2>&1 & echo $! > answer-listener.pid; }
  python "$BL_ROOT/pages/actions-map.py" > page-loop.log 2>&1; sleep "${BL_PAGE_EVERY:-60}"; done
