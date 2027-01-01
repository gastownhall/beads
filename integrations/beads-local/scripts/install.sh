#!/usr/bin/env bash
# install.sh MACHINE (pc2|server): makes the worker's folders and puts on it what the flow needs (docs/LAUNCHERS.md):
#   its settings file as paths.env, the tracker link (remote/bd*, bd-link.mjs) in <jobs folder>/tracker, and on pc2
#   start-job.ps1 when there is none yet (yours to edit for your agent program: an existing one is kept).
# Safe to run again. The server launchers bin/run-<kind>.sh are yours to write.
d=$(cd "$(dirname "$0")" && pwd); . "$d/paths.sh" || exit 2; M=$BL_CONFIG/machines; R=$BL_ROOT/remote; SJ=${BL_SERVER_JOBS:-jobs}
PJW=$(bl_remote pc2 BL_JOBS | tr / '\134')
SK=(-i "$BL_SSH_KEY" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=15)
case ${1:-} in
  pc2) [ -f "$M/pc2.env" ] || { echo "install.sh: no $M/pc2.env" >&2; exit 2; }
    bash "$R/push.sh" "$M/pc2.env" "$PJW" < /dev/null &&
    bash "$R/push.sh" "$R/bd.cmd" "$PJW\\tracker" < /dev/null &&
    bash "$R/push.sh" "$R/bd-link.mjs" "$PJW\\tracker" < /dev/null &&
    have=$(bash "$R/run.sh" "Copy-Item '$PJW\\pc2.env' '$PJW\\paths.env' -Force; Test-Path '$PJW\\start-job.ps1'" < /dev/null | tr -d '\r' | tail -1) || { echo "install.sh: pc2 FAILED" >&2; exit 1; }
    if [ "$have" = True ]; then echo "start-job.ps1 on pc2 kept as it is"; else bash "$R/push.sh" "$R/start-job.ps1" "$PJW" < /dev/null || exit 1; fi
    echo installed;;
  server) [ -f "$M/server.env" ] || { echo "install.sh: no $M/server.env" >&2; exit 2; }
    ssh "${SK[@]}" "$BL_SERVER" "mkdir -p $SJ/runs $SJ/bin $SJ/tracker" < /dev/null &&
    scp -q "${SK[@]}" "$M/server.env" "$BL_SERVER:$SJ/runs/paths.env" && scp -q "${SK[@]}" "$d/paths.sh" "$BL_SERVER:$SJ/runs/paths.sh" &&
    scp -q "${SK[@]}" "$R/bd" "$R/bd-link.mjs" "$BL_SERVER:$SJ/tracker/" && ssh "${SK[@]}" "$BL_SERVER" "chmod +x $SJ/tracker/bd" < /dev/null &&
    echo installed || { echo "install.sh: server FAILED" >&2; exit 1; };;
  this-pc) echo "this-pc needs no install";;
  *) echo "usage: install.sh pc2|server" >&2; exit 2;;
esac
