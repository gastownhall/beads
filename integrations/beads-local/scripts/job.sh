#!/usr/bin/env bash
# job.sh: the one front door for jobs, so starting a job always records it in jobs.tsv.
#   job.sh [--dry-run] start <second-PC name (BL_PC2_NAME, default pc2)|astra|grok|opus> <NAME> <action-number> <BASE-or-repo-dir> <brief-file>
#   job.sh list
# jobs.tsv columns (tab separated): start time, machine, kind, name, action, base, brief path, state
# Settings: JOB_MODEL=<name> (default BL_JOB_MODEL_DEFAULT) adds the arguments in BL_JOB_MODEL_<NAME> to a second-PC start
# (for example -Model ... -Advisor ...); BL_BRIEF_APPEND names a file appended to every brief (standing rules);
# BL_BRIEF_HEADER the header script (default scripts/brief-header.sh).
OWD=$PWD; S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; mkdir -p "$BL_DATA"; cd "$BL_DATA" || exit 1
AP=$BL_ACTION_PREFIX; SJ=${BL_SERVER_JOBS:-jobs}; PJ=$(bl_remote pc2 BL_JOBS); PJW=$(printf '%s' "$PJ" | tr / '\134')
P2=${BL_PC2_NAME:-pc2}; HDR=${BL_BRIEF_HEADER:-$S/brief-header.sh}
DRY=0; [ "${1:-}" = "--dry-run" ] && { DRY=1; shift; }
die() { echo "job.sh: REFUSED: $*" >&2; exit 2; }
TSV=jobs.tsv
ended() { # name [kind] -> 0 when collected
  local n=$1 k=${2:-}; [ -d "collected/$n" ] || { [ -n "$k" ] && [ -d "collected/$k-$n" ]; } || [ -d "collected/astra-$n" ] || [ -d "collected/grok-$n" ] || [ -d "collected/opus-$n" ] || [ -d "collected/agy-$n" ] || [ -d "collected/agys-$n" ] || grep -q "^COLLECTED .*\b$n\b" sync-loop.log 2>/dev/null; }
case "${1:-}" in
list)
  [ -s "$TSV" ] || { echo "no jobs recorded yet (jobs.tsv is empty)"; exit 0; }
  printf 'started\tmachine\tkind\tname\taction\tbase\tbrief\tstate\n'
  while IFS=$'\t' read -r t m k n a b f s; do
    st=$s; [ "$st" = started ] && ended "$n" "$k" && st=ended; printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$t" "$m" "$k" "$n" "$a" "$b" "$f" "$st"
  done < "$TSV" ;;
stop)
  [ -n "${2:-}" ] || die "usage: job.sh stop NAME"
  row=$(awk -F'	' -v n="$2" '$4==n' "$TSV" 2>/dev/null | head -1); [ -n "$row" ] || die "no job named $2 in jobs.tsv"
  k=$(echo "$row" | cut -f3); echo "NOT RUN. Nothing is stopped by this command. To stop $2 ($k), run exactly:"
  if [ "$k" = "$P2" ]; then
    echo "  1. find the process id:  bash remote/run.sh \"Select-String -Path $PJ/pids.log -Pattern '^$2 '\""
    echo "  2. stop it and its children:  bash remote/run.sh \"taskkill /T /F /PID <the number after the name>\""
  elif [ "$k" = agy ]; then
    echo "  1. find the process id:  grep '^agy-$2 ' \"${AGY_WT:-agy-wt}/pids.log\""
    echo "  2. stop it:  kill <the number after the name>"
  else
    pat="runs/astra-$2.md"; [ "$k" = grok ] && pat="task-grok-$2.prompt"; [ "$k" = opus ] && pat="task-opus-$2.prompt"; [ "$k" = agys ] && pat="agys-$2"
    echo "  ssh -i $BL_SSH_KEY -o BatchMode=yes $BL_SERVER \"pkill -f '$pat'\""
  fi ;;
start)
  [ $# -eq 6 ] || die "usage: job.sh [--dry-run] start <$P2|astra|grok|opus|agy|agys> <NAME> <action-number> <BASE-or-repo-dir> <brief-file>"
  kind=$2; name=$3; act=$4; base=$5; brief=$6
  case $brief in /*|[A-Za-z]:*) ;; *) brief=$OWD/$brief;; esac   # a relative brief path is the caller's, not BL_DATA's
  case $kind in "$P2"|astra|grok|opus|agy|agys) ;; *) die "kind must be $P2, astra, grok, opus, agy or agys";; esac
  if [ $kind = "$P2" ]; then case $name in job*) ;; *) name=job$name; echo "job.sh: Second-PC job names start with 'job': using $name";; esac; fi
  case $name in ''|*[!A-Za-z0-9._-]*) die "name may only use letters, digits, . _ -";; esac
  # accept one action (A123) or a slash-separated list (A62/A3/A121/A123); every action must exist in the register
  IFS='/' read -ra _acts <<< "$act"; [ ${#_acts[@]} -gt 0 ] || die "action must look like ${AP}123"
  for _a in "${_acts[@]}"; do
    case $_a in "$AP"[0-9]*) case ${_a#"$AP"} in *[!0-9]*) die "action must look like ${AP}123 (got $_a)";; esac;; *) die "action must look like ${AP}123 (got $_a)";; esac
    grep -qE "^\| $_a \|" "$BL_REGISTER" 2>/dev/null || die "$_a is not in the register ($BL_REGISTER)"
  done
  act1=${_acts[0]}
  [ -f "$brief" ] || die "brief file does not exist: $brief"
  [ -f "$TSV" ] && awk -F'\t' -v n="$name" '$4==n && $8!="FAILED-TO-START"{f=1} END{exit !f}' "$TSV" && die "name $name was already used (see: bash scripts/job.sh list)"
  machine=server; [ $kind = "$P2" ] && machine=$P2; [ $kind = agy ] && machine=this-pc
  # a second-PC job folder must be a full path (a short name made Windows refuse the start)
  [ $kind = "$P2" ] && case "$base" in [A-Za-z]:*) ;; *) die "a $P2 job folder must be a full path (drive letter first)";; esac
  MOD=; JM=${JOB_MODEL:-${BL_JOB_MODEL_DEFAULT:-}}
  if [ -n "$JM" ]; then v=BL_JOB_MODEL_$(printf '%s' "$JM" | tr a-z A-Z); MOD=${!v:-}; [ -n "$MOD" ] || die "JOB_MODEL=$JM: no setting $v"; fi
  AP2=${BL_BRIEF_APPEND:-}; [ -z "$AP2" ] || [ -f "$AP2" ] || die "missing $AP2 (BL_BRIEF_APPEND)"
  PSJ="$PJW\\start-job.ps1"; BRF="$PJW\\$(basename "$brief")"
  hdrmach=server; [ $kind = "$P2" ] && hdrmach=pc2; [ $kind = agy ] && hdrmach=this-pc
  tmp=; send=$brief; prepend=no
  if [ $kind != astra ] && ! grep -q '^Paths on this computer' "$brief"; then prepend=yes; fi
  if [ $DRY = 1 ]; then
    echo "DRY RUN (nothing written, nothing started)"
    echo "record: $(date '+%F %H:%M')	$machine	$kind	$name	$act	$base	$brief	started  -> $TSV"
    [ $prepend = yes ] && echo "brief: would prepend: bash $HDR $hdrmach" || echo "brief: sent as it is"
    if [ $kind = "$P2" ]; then
      echo "run: bash remote/push.sh <brief> '$PJW'"
      echo "run: bash remote/run.sh \"& $PSJ -Name $name -Dir $base -Brief $BRF -Issue $act${MOD:+ $MOD}\""
    else
      echo "run: scp <brief> $BL_SERVER:$SJ/runs/task-$kind-$name.prompt"
      echo "run: ssh $BL_SERVER \"$SJ/bin/run-$kind.sh $name $base $act\""
    fi
    exit 0
  fi
  if [ $prepend = yes ] || [ -n "$AP2" ]; then
    tmp=$(mktemp -d); send=$tmp/$(basename "$brief")
    { if [ $prepend = yes ]; then hide=${BL_HEADER_HIDE:-}; [ $kind = agy ] && hide=${AGY_HEADER_HIDE:-$hide}; BL_HEADER_HIDE=$hide bash "$HDR" $hdrmach && echo; fi && cat "$brief" && if [ -n "$AP2" ]; then echo && cat "$AP2"; fi; } > "$send" || die "could not write the brief (header or BL_BRIEF_APPEND)"
  fi
  # the planner decides every job's size when planning it (S under an hour, M 1-3 h, L 3 h or more); shown on the status page
  case "${JOB_SIZE:-}" in S|M|L) ;; *) die "give the size you planned: JOB_SIZE=S|M|L JOB_SIZE_WHY=\"...\"";; esac
  SK=(-i "$BL_SSH_KEY" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=15)
  # before launching on a machine, make sure the base branch exists there; push from this PC or origin if needed
  if [ "$kind" != "$P2" ]; then
    SR=${BL_SERVER_GIT:-$BL_SERVER:${BL_SERVER_REPO:-$SJ/repo.git}}
    LR=${BL_LOCAL_REPO:-${BL_HOME:-}}
    ORIG=${BL_ORIGIN:-origin}
    _ref=$base; case $_ref in refs/*) ;; *) _ref="refs/heads/$base";; esac
    if ! GIT_SSH_COMMAND="ssh ${SK[*]}" git -C "$LR" ls-remote --exit-code "$SR" "$_ref" "refs/tags/$base" >/dev/null 2>&1; then
      _src=""
      for _cand in "refs/heads/$base" "refs/remotes/$ORIG/$base" "refs/tags/$base" "$base"; do
        if git -C "$LR" rev-parse --verify --quiet "$_cand^{commit}" >/dev/null 2>&1; then _src=$_cand; break; fi
      done
      if [ -z "$_src" ] && git -C "$LR" fetch -q "$ORIG" "$base" 2>/dev/null; then _src="FETCH_HEAD"; fi
      if [ -n "$_src" ]; then
        _dst="refs/heads/$base"; case $_src in refs/tags/*) _dst="refs/tags/$base";; esac
        if ! GIT_SSH_COMMAND="ssh ${SK[*]}" GIT_LFS_SKIP_PUSH=1 git -C "$LR" push -q "$SR" "$_src:$_dst" 2>/dev/null; then
          _reason="could not push base branch $base to $machine ($SR)"
          printf '%s\t%s\t%s\t%s\n' "$(date '+%F %H:%M')" "$name" "$base" "$_reason" >> start-refusals.tsv
          [ -n "$tmp" ] && rm -rf "$tmp"
          die "$_reason"
        fi
      else
        _reason="base branch $base does not exist on $machine, this PC, or $ORIG"
        printf '%s\t%s\t%s\t%s\n' "$(date '+%F %H:%M')" "$name" "$base" "$_reason" >> start-refusals.tsv
        [ -n "$tmp" ] && rm -rf "$tmp"
        die "$_reason"
      fi
    fi
  fi
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\tstarted\n' "$(date '+%F %H:%M')" "$machine" "$kind" "$name" "$act" "$base" "$brief" >> "$TSV"
  printf '%s	%s	%s
' "$name" "$JOB_SIZE" "${JOB_SIZE_WHY:-}" >> job-size.tsv
  for _a in "${_acts[@]}"; do python "$S/size.py" "$_a" "$JOB_SIZE" "${JOB_SIZE_WHY:-}" >/dev/null 2>&1 || true; done   # planned size into the tracker db as a size-* label
  _reason=""
  if [ $kind = agy ]; then
    keep=$BL_DATA/agy-briefs; mkdir -p "$keep"; cp "$send" "$keep/$name.md"
    _err=$(mktemp); bash "$S/run-agy.sh" "$name" "$base" "$act1" "$keep/$name.md" 2>"$_err"; rc=$?
    [ -s "$_err" ] && cat "$_err" >&2
    if [ $rc -eq 2 ] && grep -q "does not contain base" "$_err" 2>/dev/null; then
      _reason=$(grep -m1 "does not contain base" "$_err" | sed 's/^run-agy\.sh: REFUSED: //')
      printf '%s\t%s\t%s\t%s\n' "$(date '+%F %H:%M')" "$name" "$base" "$_reason" >> start-refusals.tsv
    fi
    rm -f "$_err"
  elif [ $kind = "$P2" ]; then
    bash "$BL_ROOT/remote/push.sh" "$send" "$PJW" && bash "$BL_ROOT/remote/run.sh" "& $PSJ -Name $name -Dir $base -Brief $BRF -Issue $act1${MOD:+ $MOD}"; rc=$?
    _hdr=$(head -1 "$brief" 2>/dev/null || true)
    _stated=${JOB_BASE:-}
    [ -z "$_stated" ] && _stated=$(printf '%s' "$_hdr" | sed -n 's/.*base=\([^ "]*\).*/\1/p')
    if [ $rc -eq 0 ] && [ "${BL_CHECK_HEAD:-1}" != 0 ] && [ -n "$_stated" ] && ! printf '%s' "$_hdr" | grep -q 'layer=check'; then
      _chk=$(bash "$BL_ROOT/remote/run.sh" "\$d='$base'; \$s='$_stated'; if (-not (Test-Path (Join-Path \$d '.git'))) { exit 0 }; \$b=(git -C \$d rev-parse --verify -q \"\$s^{commit}\" 2>\$null); if (-not \$b) { \$b=(git -C \$d rev-parse --verify -q \"origin/\$s^{commit}\" 2>\$null) }; if (-not \$b) { exit 0 }; git -C \$d merge-base --is-ancestor \$b HEAD 2>\$null; if (\$LASTEXITCODE -ne 0) { \$h=(git -C \$d rev-parse --short HEAD 2>\$null); Write-Output \"HEAD \$h does not contain base \$s (\$(\$b.Substring(0, [Math]::Min(9, \$b.Length))))\"; exit 2 }" 2>&1)
      _crc=$?
      if [ $_crc -eq 2 ]; then
        rc=2
        bash "$BL_ROOT/remote/run.sh" "\$m=Select-String -Path '$PJW\\pids.log' -Pattern '^$name (\\d+)' -ErrorAction SilentlyContinue | Select-Object -Last 1; if (\$m) { taskkill /T /F /PID \$m.Matches[0].Groups[1].Value 2>\$null | Out-Null }" >/dev/null 2>&1 || true
        _reason="worktree $base $_chk (stopped $name on $P2)"
        printf '%s\t%s\t%s\t%s\n' "$(date '+%F %H:%M')" "$name" "$_stated" "$_reason" >> start-refusals.tsv
        echo "job.sh: REFUSED: wrong-base: $_reason" >&2
      fi
    fi
  else
    scp -q "${SK[@]}" "$send" "$BL_SERVER:$SJ/runs/task-$kind-$name.prompt" && ssh "${SK[@]}" "$BL_SERVER" "$SJ/bin/run-$kind.sh $name $base $act1 ${JOB_SIZE:-M}"; rc=$?
    if [ $rc -eq 0 ] && [ "${BL_CHECK_HEAD:-1}" != 0 ]; then
      _wt="${JOB_WT:-$SJ/wt}/$kind-$name"
      _chk=$(ssh "${SK[@]}" "$BL_SERVER" "w=~/$_wt; [ -d \"\$w\" ] || exit 0; b=\$(git -C \"\$w\" rev-parse --verify -q '$base^{commit}' 2>/dev/null || git -C \"\$w\" rev-parse --verify -q 'origin/$base^{commit}' 2>/dev/null); [ -z \"\$b\" ] && exit 0; git -C \"\$w\" merge-base --is-ancestor \"\$b\" HEAD 2>/dev/null || { echo \"HEAD \$(git -C \"\$w\" rev-parse --short HEAD 2>/dev/null) does not contain base $base (\${b:0:9})\"; exit 2; }" 2>&1)
      _crc=$?
      if [ $_crc -eq 2 ]; then
        rc=2
        _pat="runs/astra-$name.md"; [ "$kind" = grok ] && _pat="task-grok-$name.prompt"; [ "$kind" = opus ] && _pat="task-opus-$name.prompt"; [ "$kind" = agys ] && _pat="agys-$name"
        ssh "${SK[@]}" "$BL_SERVER" "pkill -f '$_pat' 2>/dev/null || true" >/dev/null 2>&1 || true
        _reason="worktree $_wt $_chk (stopped $kind-$name on server)"
        printf '%s\t%s\t%s\t%s\n' "$(date '+%F %H:%M')" "$name" "$base" "$_reason" >> start-refusals.tsv
        echo "job.sh: REFUSED: wrong-base: $_reason" >&2
      fi
    fi
  fi
  [ -n "$tmp" ] && rm -rf "$tmp"
  if [ $rc -ne 0 ]; then
    sed -i "\$ s/\tstarted\$/\tFAILED-TO-START/" "$TSV"
    if [ -n "$_reason" ]; then
      echo "job.sh: REFUSED: wrong-base: $_reason (recorded as FAILED-TO-START)" >&2
    else
      echo "job.sh: launcher failed (rc=$rc); recorded as FAILED-TO-START" >&2
    fi
  fi
  exit $rc ;;
*) echo "usage: job.sh [--dry-run] start <$P2|astra|grok|opus|agy|agys> <NAME> <action-number> <BASE-or-repo-dir> <brief-file> | job.sh list | job.sh stop NAME"; exit 2 ;;
esac
