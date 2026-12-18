#!/usr/bin/env bash
# sync.sh [pc2|server ...]: the tracker link. Fetches every machine's queued tracker requests
# at the same time, applies them here in one pass through the real tracker (apply.py), then pushes the fresh snapshot
# and results back and files the requests under outbox/done. Run every 3 minutes by sync-loop.sh; safe by hand.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; mkdir -p "$BL_DATA"; cd "$BL_DATA" || exit 1
[ -d .sync.lock ] && [ -n "$(find .sync.lock -maxdepth 0 -mmin +15)" ] && { rmdir .sync.lock; echo "tracker link: removed a lock older than 15 min (a sync was killed)"; }
mkdir .sync.lock 2>/dev/null || { echo "tracker link: another sync is running, skipped"; exit 0; }; trap 'rmdir .sync.lock' EXIT
# a new register row gets its issue before requests for it arrive; only when the register changed
if [ ! -f .seeded ] || [ "$BL_REGISTER" -nt .seeded ]; then python "$S/reconcile.py" seed | sed 's/^/tracker link seeded: /'; touch .seeded; fi
P2=${BL_PC2_NAME:-pc2}
[ $# -gt 0 ] || set -- ${BL_MACHINES:-$P2 server}
# "in progress" means a live job; stale claims go back to open: every round, before requests are applied
python "$S/settle.py" 2>&1 | tail -3 | sed 's/^/tracker link /'
# each open action's stage is written into the tracker: the page reflects it; apply.py below writes the snapshot
python "$S/stage.py" --in-sync 2>&1 | tail -3 | sed 's/^/tracker link /'
# answers sent from the status page: keep the answer listener up (own pid file only, never by name), then apply the inbox.
# BL_ANSWER_LISTENER=0 turns this off.
if [ "${BL_ANSWER_LISTENER:-1}" != 0 ]; then
  if ! { [ -f answer-listener.pid ] && kill -0 "$(cat answer-listener.pid)" 2>/dev/null; }; then
    nohup python "$S/answer-listener.py" < /dev/null >> answer-listener.log 2>&1 & echo $! > answer-listener.pid; sleep 1
    kill -0 "$(cat answer-listener.pid)" 2>/dev/null && echo "tracker link: answer listener started (pid $(cat answer-listener.pid))"       || { echo "tracker link: answer listener NOT running: $(tail -1 answer-listener.log); the page falls back to copy-and-paste"; rm -f answer-listener.pid; }
  fi
  python "$S/apply-answers.py" 2>&1 | tail -3 | sed 's/^/tracker link /'
  python "$S/reassess.py" 2>&1 | tail -4 | sed 's/^/tracker link /'   # owner "Ask for a reassessment" requests (this PC)
fi
SK=(-i "$BL_SSH_KEY" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=15); SH="$BL_SERVER"
LT=$(bl_remote pc2 BL_TRACKER); LTW=$(printf '%s' "$LT" | tr / '\134'); ST=$(bl_remote server BL_TRACKER); ST="~${ST#?HOME}"
fetch() { # machine -> lines "name base64" in .got-machine ; .down-machine when unreachable
  rm -f .down-$1
  if [ $1 = "$P2" ]; then
    bash "$BL_ROOT/remote/run.sh" "Get-ChildItem '$LTW\outbox\*.json' -ErrorAction SilentlyContinue | % { \$_.Name + ' ' + [Convert]::ToBase64String([IO.File]::ReadAllBytes(\$_.FullName)) }" < /dev/null 2>/dev/null | tr -d '\r' > .got-$1 || touch .down-$1
  else
    ssh "${SK[@]}" "$SH" "cd $ST/outbox 2>/dev/null && for f in *.json; do [ -f \"\$f\" ] && echo \"\$f \$(base64 -w0 \"\$f\")\"; done; true" < /dev/null > .got-$1 2>/dev/null || touch .down-$1
  fi; }
# wait only for these jobs: a bare wait also waits for the answer listener started above and hangs the round
pids=(); for m in "$@"; do fetch $m & pids+=($!); done; wait "${pids[@]}"
up=()
for m in "$@"; do
  [ -f .down-$m ] && { echo "tracker link $m: not reachable"; continue; }
  mkdir -p inbox/$m; : > .names-$m
  while read -r n b; do case $n in *[!A-Za-z0-9._-]*|'') continue;; esac; printf '%s' "$b" | base64 -d > "inbox/$m/$n" && echo "$n" >> .names-$m; done < .got-$m
  up+=($m)
done
[ ${#up[@]} -gt 0 ] || { python "$S/apply.py" | tail -1; exit 0; }   # no machine answered: the snapshot (stages) is still refreshed
python "$S/apply.py" "${up[@]}" || { echo "tracker link FAILED: apply"; exit 1; }
push() {
  local m=$1 names; names=$(tr '\n' ' ' < .names-$m); mkdir -p .snap-$m; cp snapshot/*.json .snap-$m/; [ -f results-$m.log ] && tail -200 results-$m.log > .snap-$m/results.log || : > .snap-$m/results.log
  if [ $m = "$P2" ]; then
    tar -c -f - -C .snap-$m . | ssh -i "$BL_PC2_KEY" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=15 "$BL_PC2" "cd /d \"$LTW\" && (if not exist snapshot mkdir snapshot) && (if not exist outbox\done mkdir outbox\done) && tar -x -f - -C snapshot && copy /y snapshot\results.log results.log >nul && (for %n in ($names) do @move /y outbox\%n outbox\done >nul 2>nul) & exit /b 0" || echo "tracker link $P2: push FAILED"
  else
    tar -c -f - -C .snap-$m . | ssh "${SK[@]}" "$SH" "mkdir -p $ST/outbox/done $ST/snapshot && cd $ST && tar -x -f - -C snapshot && cp snapshot/results.log results.log && cd outbox && for n in $names; do mv -f \"\$n\" done/ 2>/dev/null; done; true" || echo "tracker link server: push FAILED"
  fi; }
pids=(); for m in "${up[@]}"; do push $m & pids+=($!); done; wait "${pids[@]}"
# the status page on the local network for a phone (docs/DASHBOARD.md): keep page-server.py running (BL_PAGE_PORT, default 8780)
PP=${BL_PAGE_PORT:-8780}
if ! curl -s -o /dev/null -m 3 http://127.0.0.1:$PP/; then
  nohup python "$S/page-server.py" $PP < /dev/null >> page-server.log 2>&1 & echo $! > page-server.pid
  echo "tracker link: page server started on port $PP (pid $(cat page-server.pid))"
fi
