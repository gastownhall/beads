#!/usr/bin/env bash
# watch-loop.sh: run wait-ended.sh again and again, so the lead is never left without a waiter (9 Dec: the waiter exited
# after every alert and was restarted by hand each time). Each alert line goes to stdout, one event per line; run it under
# a streaming monitor. One copy only (pid file).
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; cd "$BL_DATA" || exit 1   # pid file and state in the data folder
[ -f watch-loop.pid ] && kill -0 "$(cat watch-loop.pid)" 2>/dev/null && { echo "watch-loop already running (pid $(cat watch-loop.pid))"; exit 0; }
echo $$ > watch-loop.pid; trap '[ "$(cat watch-loop.pid 2>/dev/null)" = "$$" ] && rm -f watch-loop.pid' EXIT
parent=$PPID
while kill -0 "$parent" 2>/dev/null; do   # ends with the monitor that started it (9 Dec: an expired monitor left an orphan loop)
  # 4. the job queue is running low: the lead writes more briefs before builders go idle; once per low stretch
  Q="${BL_QUEUE:-${BL_DATA:-.}/job-queue}"
  if [ -f "$Q/LOW" ] && [ ! -f "$Q/LOW.told" ]; then touch "$Q/LOW.told"; echo "Beads Local: job queue low ($(ls "$Q"/*.md 2>/dev/null | wc -l) ready briefs left, $(date +%H:%M)): write more briefs"; fi
  [ -f "$Q/LOW" ] || rm -f "$Q/LOW.told"
  if [ -f "$Q/NEED" ] && ! cmp -s "$Q/NEED" "$Q/NEED.told" 2>/dev/null; then cp "$Q/NEED" "$Q/NEED.told"; echo "Beads Local: builders free with nothing queued ($(date +%H:%M)): $(cat "$Q/NEED")write briefs for them"; fi
  out=$(bash "$S/wait-ended.sh" 2>&1)
  [ -n "$out" ] && printf '%s\n' "$out" | grep -v '^\s*$'
  sleep 5
done
