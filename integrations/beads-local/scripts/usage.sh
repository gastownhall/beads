#!/usr/bin/env bash
# usage.sh: one sample of every machine's use, appended to $BL_DATA/usage.csv (recorded so no machine sits
# idle unnoticed). Columns: time,machine,cpu_percent,mem_percent,jobs,cores. Server cpu = load / cores.
# Same connection per machine also lists the live jobs into $BL_DATA/running.tsv: time,machine,job,started,action.
#   pc2: jobL*.start with no .end in the jobs folder; server: running astra/grok/opus jobs and prove-ref runs (from ps);
#   this-pc: the heavy-queue lock holder and a live build cut ($BL_OUT/heavy.lock, $BL_OUT/cut.lock; both optional, see docs/LAUNCHERS.md). An unreachable machine keeps its previous rows.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; mkdir -p "$BL_DATA"; cd "$BL_DATA" || exit 1
# one round at a time: two rounds at once delete each other's .run-*.part files and make live jobs look gone
mkdir .usage.lock 2>/dev/null || { [ -n "$(find .usage.lock -maxdepth 0 -mmin +10)" ] && rmdir .usage.lock && mkdir .usage.lock; } || { echo "usage: another round is running, skipped"; exit 0; }
trap 'rmdir .usage.lock 2>/dev/null' EXIT
[ -f usage.csv ] || echo "time,machine,cpu_percent,mem_percent,jobs,cores" > usage.csv
t=$(date '+%Y-%m-%d %H:%M'); SK=(-i "$BL_SSH_KEY" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=10)
LJ=$(bl_remote pc2 BL_JOBS); P2=${BL_PC2_NAME:-pc2}; rm -f .run-*.part
# extra process kinds seen.ps1 reports (BL_SEEN_APPS, e.g. "My app windows=myapp.exe,electron.exe"); sent along to the second PC
SEENENV="\$env:BL_SEEN_APPS='${BL_SEEN_APPS:-}'; "
PSQ='$c=[math]::Round((Get-CimInstance Win32_Processor | Measure-Object LoadPercentage -Average).Average); $o=Get-CimInstance Win32_OperatingSystem; $m=[math]::Round(100-100*$o.FreePhysicalMemory/$o.TotalVisibleMemorySize); $j=@(Get-Process '"${BL_PROCESS_NAMES:-claude,node}"' -ErrorAction SilentlyContinue).Count; "$c,$m,$j,$([Environment]::ProcessorCount)"'
# a second-PC job counts as running only while its recorded process lives (pids.log in its jobs folder: "<name> <pid> <folder>"),
# and a job whose report was written 15+ min ago without an end marker gets one (it finished but did not exit). The report is
# <jobs folder>/<n>-REPORT.md, or <folder>/<BL_WT_REPORT_DIR>/<n>.md when that setting names a folder inside the job's worktree.
PSL='$J="'$LJ'"; $RD="'"${BL_WT_REPORT_DIR:-}"'"; Get-ChildItem "$J/*.start" -ErrorAction SilentlyContinue | % { $n=$_.BaseName; $alive=$true; $pl=Select-String -Path "$J/pids.log" -Pattern ("^"+$n+" ") -ErrorAction SilentlyContinue | Select-Object -Last 1; if ($pl) { $pp=($pl.Line -split " ")[1]; if ($pp -match "^[0-9]+$" -and -not (Get-Process -Id $pp -ErrorAction SilentlyContinue)) { $alive=$false }; $w=($pl.Line -split " ")[2]; $sn=$n -replace "^job",""; $rfs=@("$J/$sn-REPORT.md"); if ($RD -and $w) { $rfs+="$w/$RD/$sn.md" }; foreach ($rf in $rfs) { if ((Test-Path $rf) -and (Get-Item $rf).LastWriteTime -lt (Get-Date).AddMinutes(-15) -and -not (Test-Path "$J/$n.end")) { "report written, job did not exit (marked by usage.sh)" | Set-Content "$J/$n.end"; $alive=$false } } }; if ($alive -and -not (Test-Path "$J/$n.end")) { $i=""; $p="$J/$n.ps1"; if (Test-Path $p) { $m=Select-String -Path $p -Pattern "update .([^ ]+). --claim" | Select-Object -First 1; if ($m) { $i=$m.Matches[0].Groups[1].Value } }; "JOB|$n|"+$_.LastWriteTime.ToString("yyyy-MM-dd HH:mm")+"|"+$i } }; Get-ChildItem "$J/*.end" -ErrorAction SilentlyContinue | % { "END|"+$_.BaseName }'
( p=$(powershell -NoProfile -Command "$PSQ" 2>/dev/null | tr -d '\r'); [ -n "$p" ] && echo "$t,this-pc,$p" >> usage.csv
  : > .run-this-pc.part; : > .end-this-pc.part
  # Antigravity jobs on this computer (run-agy.sh): live while the pid in $AGY_WT/pids.log lives and no .end exists
  if [ -n "${AGY_WT:-}" ] && [ -f "$AGY_WT/pids.log" ]; then while read -r n pid; do
      if [ -f "$AGY_WT/$n.end" ]; then echo "$n" >> .end-this-pc.part
      elif kill -0 "$pid" 2>/dev/null; then echo "$t,this-pc,$n,$(date -r "$AGY_WT/$n.log" '+%F %H:%M' 2>/dev/null)," >> .run-this-pc.part; fi
    done < "$AGY_WT/pids.log"; fi
  powershell -NoProfile -ExecutionPolicy Bypass -File "$S/seen.ps1" 2>/dev/null | tr -d '\r' | awk -F'|' -v t="$t" '$1=="SEEN"{print t",this-pc,"$2","$3","$4","$5}' > .seen-this-pc.part
  if [ -f "$BL_OUT/heavy.lock/owner" ]; then
    read -r hp hl hs hw _ < "$BL_OUT/heavy.lock/owner"
    _h_alive=0
    case "${hw:-}" in
      w:[0-9]*) _wp=${hw#w:}; tasklist //FI "PID eq $_wp" 2>/dev/null | grep -qw "$_wp" && _h_alive=1 ;;
      *) [ -n "${hp:-}" ] && { kill -0 "$hp" 2>/dev/null || tasklist //FI "PID eq $hp" 2>/dev/null | grep -qw "$hp"; } && _h_alive=1 ;;
    esac
    [ "$_h_alive" = 1 ] && echo "$t,this-pc,heavy:$hl,$(date +%F) $hs," >> .run-this-pc.part
  fi
  if [ -f "$BL_OUT/cut.lock" ]; then ( . "$BL_OUT/cut-lock-lib.sh" 2>/dev/null; cutlock_alive "$CUT_LOCK" && echo "$t,this-pc,cut:build-$(cutlock_get build),$(cutlock_get started),$(cutlock_get phase)" >> .run-this-pc.part
    # a cut in its checks phase also shows on the machine that runs the checks (BL_CHECKS_MACHINE)
    [ "$(cutlock_get phase)" = checks ] && echo "$t,${BL_CHECKS_MACHINE:-$P2},cut:build-$(cutlock_get build) ${BL_CHECKS_LABEL:-checks},$(cutlock_get started)," >> .run-this-pc.part ); fi ) &
( out=$(bash "$BL_ROOT/remote/run.sh" "$PSQ; $PSL; $SEENENV$(cat "$S/seen.ps1")" < /dev/null 2>/dev/null | tr -d '\r'); l=$(printf '%s\n' "$out" | grep -m1 -E '^[0-9]+,[0-9]+,')
  case $l in [0-9]*,*) echo "$t,$P2,$l" >> usage.csv; printf '%s\n' "$out" | awk -F'|' -v t="$t" -v m="$P2" '$1=="JOB"{print t","m","$2","$3","$4}' > .run-$P2.part; printf '%s
' "$out" | awk -F'|' -v t="$t" -v m="$P2" '$1=="SEEN"{print t","m","$2","$3","$4","$5}' > .seen-$P2.part; printf '%s
' "$out" | awk -F'|' '$1=="END"{print $2}' > .end-$P2.part;; *) echo "$t,$P2,,,,unreachable" >> usage.csv;; esac ) &
( out=$(ssh "${SK[@]}" "$BL_SERVER" 'n=$(nproc); l=$(cut -d" " -f1 /proc/loadavg); m=$(free | awk "/Mem:/{printf \"%d\", 100*\$3/\$2}"); j=$(pgrep -fc "prove.mjs|codex exec|grok|claude" ); echo "$(awk -v l=$l -v n=$n "BEGIN{c=100*l/n; if(c>100)c=100; printf \"%d\", c}"),$m,$j,$n"
ps -eo etimes=,args= | while read -r e a; do
  x=$(echo "$a" | sed -n "s|.*runs/astra-\([A-Za-z0-9._-]*\)\.md.*|astra-\1|p;s|.*task-grok-\([A-Za-z0-9._-]*\)\.prompt.*|grok-\1|p;s|.*task-opus-\([A-Za-z0-9._-]*\)\.prompt.*|opus-\1|p;s|.*task-agys-\([A-Za-z0-9._-]*\)\.prompt.*|agys-\1|p;s|.*You are job \(agys-[A-Za-z0-9._-]*\) .*|\1|p;s|^/bin/bash [^ ]*/prove-ref \([^ ]*\) \([a-z]*\).*|prove:\1:\2|p" | head -1); [ -n "$x" ] && echo "JOB|$x|$e"; done | sort -t"|" -k2,2 -k3,3nr | awk -F"|" "!s[\$2]++"; for f in ~/'"${BL_SERVER_JOBS:-jobs}"'/runs/*.end; do [ -f "$f" ] && echo "END|$(basename "$f" .end)"; done; '"$(cat "$S/seen-server.sh")" < /dev/null 2>/dev/null | tr -d '\r'); s=$(printf '%s\n' "$out" | head -1)
  case $s in [0-9]*,*) echo "$t,server,$s" >> usage.csv; printf '%s\n' "$out" | awk -F'|' -v t="$t" '$1=="JOB"{print t",server,"$2","$3","}' | while IFS=, read -r a b c d e; do echo "$a,$b,$c,$(date -d "$d seconds ago" '+%Y-%m-%d %H:%M'),$e"; done > .run-server.part; printf '%s
' "$out" | awk -F'|' -v t="$t" '$1=="SEEN"{print t",server,"$2","$3","$4","$5}' > .seen-server.part; printf '%s
' "$out" | awk -F'|' '$1=="END"{print $2}' > .end-server.part;; *) echo "$t,server,,,,unreachable" >> usage.csv;; esac ) &
wait
# assemble running.tsv (comma separated, header first); a machine that did not answer keeps its old rows
reached=; { echo "time,machine,job,started,action"
  for m in this-pc $P2 server; do
    if [ -f .run-$m.part ]; then reached="$reached $m"; cat .run-$m.part; else [ -f running.tsv ] && awk -F, -v m=$m '$2==m' running.tsv; fi
  done; } > running.tsv.new && mv running.tsv.new running.tsv; rm -f .run-*.part
# job states in jobs.tsv, from the end markers (a job that starts and finishes between two rounds is not missed):
#   finish marker (.end) seen -> ended; live -> running; neither, machine answered, 10+ min after start -> missing; still so next round -> lost (died unfinished)
if [ -s jobs.tsv ]; then
  now=$(date +%s); cat .end-*.part 2>/dev/null | sed 's/^/END,/' > .ends.csv
  awk -F'	' -v OFS='	' -v reached="$reached" -v now="$now" -v p2="$P2" '
    FILENAME==".ends.csv"{ e[$2]=1; next }
    FILENAME=="running.tsv"{ if(FNR>1){r[$3]=1; split($3,a,":"); r[a[1]]=1} next }
    { n=$4; mm=($2==p2)?p2:($2=="this-pc")?"this-pc":"server"; live=(n in r)||(("astra-" n) in r)||(("grok-" n) in r)||(("opus-" n) in r)||(("agy-" n) in r)||(("agys-" n) in r)
      done_=(n in e)||(("astra-" n) in e)||(("grok-" n) in e)||(("opus-" n) in e)||(("agy-" n) in e)||(("agys-" n) in e)
      if($8=="started"||$8=="running"||$8=="missing"){
        if(live)$8="running"; else if(index(reached,mm)&&done_)$8="ended";
        else if(index(reached,mm)){ cmd="date -d \"" $1 "\" +%s"; cmd|getline st; close(cmd); if(now-st>600)$8=($8=="missing")?"lost":"missing" } }
      print }' FS=, .ends.csv FS=, running.tsv FS='	' jobs.tsv > jobs.tsv.new && mv jobs.tsv.new jobs.tsv
fi
rm -f .end-*.part .ends.csv
# seen.tsv: what each machine's own process list shows (seen.ps1, seen-server.sh), so work no agent registered still shows;
# time,machine,what,processes,oldest_min,cores_now. A machine that did not answer keeps its old rows.
{ echo "time,machine,what,processes,oldest_min,cores_now"; for m in this-pc $P2 server; do if [ -f .seen-$m.part ]; then cat .seen-$m.part; else [ -f seen.tsv ] && awk -F, -v m=$m '$2==m' seen.tsv; fi; done; } > seen.tsv.new && mv seen.tsv.new seen.tsv; rm -f .seen-*.part
