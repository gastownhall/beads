#!/usr/bin/env bash
# collect.sh: brings home every job that ended since the last round, without the lead asking.
# PC2: job*.end -> its report, log (when no report exists) and bundles copied to $BL_DATA/collected/<job>/, bundle heads
#   fetched into refs/remotes/<BL_PC2_NAME>/*. Server: astra-/grok-/opus-/agy-/agys-NAME.end -> branch fetched to refs/remotes/server/<kind>-NAME,
#   reply copied. A fetched branch is pushed to BL_GIT_REMOTE as BL_BRANCH_PREFIX/<name> (nothing is pushed when BL_GIT_REMOTE is empty).
#   Records every collected job in collected/index.tsv (permanent; survives sync-loop.log rotation). Prints one COLLECTED line per job.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; mkdir -p "$BL_DATA"; cd "$BL_DATA" || exit 1
mkdir -p collected; touch collected/done.txt collected/index.tsv
record_idx() { # finished_at, job, exit, branch_sha, pushed
  printf '%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" "$5" >> collected/index.tsv; }
handover() { # job, exit_text, branch, sha, report_file — one handover path for both PC2 and server jobs
  [ -n "$3" ] && [ -n "$4" ] || return 0
  python "$S/landqueue.py" queue-collected "$1" "$2" "$3" "$4" "$5" 2>/dev/null
  case "$2" in
    "exit 0"|"exit 0 "*|"exit=0"|"exit=0 "*) bash "$S/side-checks.sh" "$1" "$3" "$4" 2>/dev/null ;;
  esac
}
SK=(-i "$BL_SSH_KEY" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=15)
LJ=$(bl_remote pc2 BL_JOBS | tr / '\134'); GITL=$(bl_remote pc2 BL_GIT | tr / '\134'); BS=$(printf '%b' '\134'); BP=${BL_BRANCH_PREFIX:-job}; GR=${BL_GIT_REMOTE:-}; SJ=${BL_SERVER_JOBS:-jobs}; P2=${BL_PC2_NAME:-pc2}
ends=$(bash "$BL_ROOT/remote/run.sh" "Get-ChildItem '$LJ\job*.end','$LJ\L[0-9]*.end' -ErrorAction SilentlyContinue | % { \$_.BaseName + ' ' + \$_.LastWriteTime.ToString('yyyy-MM-dd HH:mm') + ' | ' + (Get-Content \$_.FullName -TotalCount 1 -ErrorAction SilentlyContinue) }" < /dev/null 2>/dev/null | tr -d '\r')
while read -r job fdate ftime sep rest; do
  case $job in job[A-Za-z][A-Za-z0-9._-]*|L[0-9]*) ;; *) continue;; esac
  grep -qx "$P2/$job" collected/done.txt && continue
  n=${job#job}; d=collected/$job; mkdir -p "$d"
  bash "$BL_ROOT/remote/run.sh" "Get-ChildItem '${LJ}${BS}${n}-REPORT.md','${LJ}${BS}${n}*.bundle','${LJ}${BS}${job}.log' -ErrorAction SilentlyContinue | % { \$_.Name + ' ' + [Convert]::ToBase64String([IO.File]::ReadAllBytes(\$_.FullName)) }" < /dev/null 2>/dev/null | tr -d '\r' |
    while read -r f b; do case $f in *[!A-Za-z0-9._-]*|'') continue;; esac; printf '%s' "$b" | base64 -d > "$d/$f"; done
  heads=; pushed=no
  for b in "$d"/*.bundle; do [ -f "$b" ] || continue
    ab=$PWD/$b; command -v cygpath >/dev/null 2>&1 && ab=$(cygpath -m "$ab")   # git -C changes folder: the bundle path must be absolute
    for h in $(git -C "$BL_HOME" bundle list-heads "$ab" 2>/dev/null | awk '{print $2}' | grep '^refs/heads/'); do
      git -C "$BL_HOME" fetch -q "$ab" "+$h:refs/remotes/$P2/${h#refs/heads/}" 2>/dev/null && heads="$heads $P2/${h#refs/heads/}@$(git -C "$BL_HOME" rev-parse --short=8 "refs/remotes/$P2/${h#refs/heads/}")"; done; done
  log_br=; log_sha=
  if [ -s "$d/$job.log" ]; then
    IFS=$'\t' read -r log_br log_sha < <(python "$S/landqueue.py" extract-report "$d/$job.log" "$d/$job.md" 2>/dev/null)
  fi
  rep="$d/$n-REPORT.md"; [ -s "$rep" ] || rep="$d/$job.md"
  res=$(grep -m1 -iE "RESULT" -A1 "$rep" 2>/dev/null | tr '\n' ' ' | cut -c1-260)
  [ -z "$res" ] && [ -s "$d/$job.log" ] && res=$(grep -iE "RESULT|PASS|FAIL|Structure" "$d/$job.log" 2>/dev/null | tail -n 1 | tr '\n' ' ' | cut -c1-260)
  br_plain=${heads# }
  for h in $heads; do r=${h%@*}; b=${r#$P2/}; case $b in $BP/*) [ -n "$GR" ] && git -C "$BL_HOME" push -q "$GR" "+refs/remotes/$r:refs/heads/$b" 2>/dev/null && heads="$heads (pushed)" && pushed=yes;; esac; done
  if [ -z "$br_plain" ] && [ -n "$log_br" ] && [ -n "$log_sha" ]; then
    br_plain="$P2/$log_br@$log_sha"; heads=" $br_plain"; pushed=yes
  fi
  echo "COLLECTED $job ($rest):$heads | ${res:-no report file} | files in $BL_DATA/$d"
  record_idx "$fdate $ftime" "$job" "$rest" "$br_plain" "$pushed"
  for h in $br_plain; do r=${h%@*}; b=${r#$P2/}; s=${h#*@}; handover "$job" "$rest" "$b" "$s" "$rep"; done
  echo "$P2/$job" >> collected/done.txt
done <<< "$ends"
ends=$(ssh "${SK[@]}" "$BL_SERVER" "cd $SJ/runs && for f in astra-*.end grok-*.end opus-*.end agy-*.end agys-*.end; do [ -f \"\$f\" ] && echo \"\${f%.end} \$(stat -c %Y \"\$f\") | \$(head -1 \"\$f\")\"; done; true" < /dev/null 2>/dev/null | tr -d '\r')
while read -r job fepoch sep rest; do
  case $job in astra-*|grok-*|opus-*|agy-*|agys-*) ;; *) continue;; esac
  grep -qx "server/$job" collected/done.txt && continue
  d=collected/$job; mkdir -p "$d"
  scp -q "${SK[@]}" "$BL_SERVER:$SJ/runs/$job.md" "$d/" 2>/dev/null
  sha=; pushed=no; GIT_SSH_COMMAND="ssh ${SK[*]}" git -C "$BL_HOME" fetch -q "$BL_SERVER:${BL_SERVER_REPO:-$SJ/project.git}" "+refs/heads/$BP/$job:refs/remotes/server/$job" 2>/dev/null && sha=$(git -C "$BL_HOME" rev-parse --short=8 "refs/remotes/server/$job")
  res=$(grep -m1 -iE "RESULT" -A3 "$d/$job.md" 2>/dev/null | grep -v RESULT | tr '\n' ' ' | cut -c1-260)
  sha_plain=$sha
  [ -n "$sha" ] && [ -n "$GR" ] && git -C "$BL_HOME" push -q "$GR" "+refs/remotes/server/$job:refs/heads/$BP/$job" 2>/dev/null && sha="$sha (pushed to $GR as $BP/$job)" && pushed=yes
  fdt=$(date -d "@$fepoch" '+%Y-%m-%d %H:%M' 2>/dev/null || date '+%Y-%m-%d %H:%M')
  echo "COLLECTED $job ($rest): server/$job@${sha:-no branch} | ${res:-no reply file} | files in $BL_DATA/$d"
  record_idx "$fdt" "$job" "$rest" "server/$job@${sha_plain:-no branch}" "$pushed"
  handover "$job" "$rest" "$BP/$job" "$sha_plain" "$d/$job.md"
  echo "server/$job" >> collected/done.txt
done <<< "$ends"
# Local this-pc agy jobs whose server upload failed (e.g. shell/network error): collect from $AGY_WT directly
if [ -n "${AGY_WT:-}" ] && [ -d "$AGY_WT" ]; then
  for ef in "$AGY_WT"/agy-*.end; do [ -f "$ef" ] || continue
    job=$(basename "$ef" .end)
    grep -qx "server/$job" collected/done.txt && continue
    grep -qx "this-pc/$job" collected/done.txt && continue
    d=collected/$job; mkdir -p "$d"
    [ -s "$AGY_WT/$job.md" ] && cp "$AGY_WT/$job.md" "$d/$job.md"
    [ -s "$AGY_WT/$job.log" ] && cp "$AGY_WT/$job.log" "$d/$job.log"
    rest=$(head -1 "$ef" | tr -d '\r')
    fdt=$(date -r "$ef" '+%Y-%m-%d %H:%M' 2>/dev/null || date '+%Y-%m-%d %H:%M')
    res=$(grep -m1 -iE "RESULT" -A3 "$d/$job.md" 2>/dev/null | grep -v RESULT | tr '\n' ' ' | cut -c1-260)
    echo "COLLECTED $job ($rest): this-pc/$job@local | ${res:-no reply file} | files in $BL_DATA/$d"
    record_idx "$fdt" "$job" "$rest" "this-pc/$job@local" "no"
    echo "this-pc/$job" >> collected/done.txt
  done
fi
