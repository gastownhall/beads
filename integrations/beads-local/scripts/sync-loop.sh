#!/usr/bin/env bash
# sync-loop.sh [seconds]: runs the tracker link every 3 minutes for as long as this PC is up, independent of the load
# monitor (writes from the worker machines would otherwise wait for the next monitor round). One copy only
# (pid file). load-watch.sh says so when it is not running. Log: $BL_DATA/sync-loop.log (last lines only matter).
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; mkdir -p "$BL_DATA"; cd "$BL_DATA" || exit 1
[ -f sync-loop.pid ] && kill -0 "$(cat sync-loop.pid)" 2>/dev/null && { echo "tracker link: sync loop already running (pid $(cat sync-loop.pid))"; exit 0; }
echo $$ > sync-loop.pid; trap 'rm -f sync-loop.pid' EXIT
while :; do
  n=$((${n:-0}+1)); C0=$SECONDS
  { date '+== %H:%M:%S'; TM=""
    t() { local a=$SECONDS; "$@"; TM="$TM $T_NAME $((SECONDS-a))s"; }   # per-step seconds, one "times:" line per cycle
    T_NAME=sync t bash "$S/sync.sh" 2>&1
    # collect and usage talk to different files and machines: side by side (owner 9 Dec: a round should take about 3 min)
    T_NAME=collect+usage t eval '{ bash "$S/usage.sh" > .usage.out 2>&1 & up=$!; bash "$S/collect.sh" 2>&1 | cut -c1-400; wait $up; cat .usage.out; }'
    T_NAME=sweep t bash "$S/publish-sweep.sh" 2>&1
    # a job that died unfinished (a machine restarted under it) is picked up once, where it stopped
    awk -F'	' '$8=="lost"{print $4}' jobs.tsv 2>/dev/null | while read -r j; do bash "$S/resume.sh" "$j" 2>&1; done
    [ -n "${BL_TRAIN_CMD:-}" ] && { T_NAME=train t bash -c "$BL_TRAIN_CMD --due" 2>&1; }   # build train: the project's own script, started when due (BL_TRAIN_EVERY_MIN)
    T_NAME=fixes t python "$S/fix-from-checks.py" 2>&1 | grep -v "nothing new"   # owner 10 Dec: a review with HIGH/MEDIUM becomes a fix job by itself
    T_NAME=hold-guards t python "$S/hold_guards.py" sync 2>&1 | grep -v "nothing new"   # owner 10 Dec: retry timed-out proofs, rebase when prerequisite publishes
    T_NAME=find-work t python "$S/find_work.py" sync 2>&1 | grep -v "nothing new"   # owner 10 Dec: list unclaimed open actions, queue GAP fix briefs
    T_NAME=autostart t bash "$S/autostart.sh" 2>&1   # queued briefs start as builder slots free up (docs: scripts/autostart.sh)
    [ -f "${BL_PLAN:-$BL_DATA/build-plan.txt}" ] && { T_NAME=roll-plan t python "$S/roll-plan.py" 2>&1; }   # rolling five-build plan (docs/BUILD-PLAN.md)
    T_NAME=dashboard t eval 'python "$BL_ROOT/pages/dashboard.py" 2>&1 | tail -1'
    T_NAME=actions-map t eval 'python "$BL_ROOT/pages/actions-map.py" 2>&1 | tail -1'   # the page (docs/DASHBOARD.md)
    T_NAME=selfcheck t eval 'python "$S/selfcheck.py" 2>&1 | tail -20'   # self-check after the page, so its page-age check sees this round
    T_NAME=alerts t python "$S/alerts.py" check 2>&1   # append new alerts to alerts.txt for wait-ended.sh to read
    [ $((n % 10)) -eq 1 ] && bash "$S/publish-workflow.sh" 2>&1 | tail -1; echo "times:$TM (cycle $((SECONDS-C0))s)"; } >> sync-loop.log 2>&1
  tail -400 sync-loop.log > sync-loop.log.t && mv sync-loop.log.t sync-loop.log
  sleep "${BL_SYNC_PAUSE:-60}"   # pause between rounds (was the first argument, 180 s)
done
