#!/bin/bash
# load-report.sh: one screen on what every machine is doing and what is waiting. Read-only. Appends a line to $BL_DATA/load-log.tsv.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"
cd "$BL_HOME" || exit 1
SK=(-i "$BL_SSH_KEY" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=8); JP=${BL_JOB_PROCESS:-claude}
LJ=$(bl_remote pc2 BL_JOBS | tr / '\\'); SRV_OUT=$(bl_remote server BL_OUT)
now=$(date '+%F %H:%M')
pc=$(powershell -NoProfile -Command "\$c=(Get-CimInstance Win32_Processor).LoadPercentage; \$o=Get-CimInstance Win32_OperatingSystem; \"\$c \"+[math]::Round((\$o.TotalVisibleMemorySize-\$o.FreePhysicalMemory)/\$o.TotalVisibleMemorySize*100)" 2>/dev/null | tr -d '\r')
ln=$(timeout 60 bash "$BL_ROOT/remote/run.sh" '$c=(Get-CimInstance Win32_Processor).LoadPercentage; $o=Get-CimInstance Win32_OperatingSystem; $j=@(Get-Process '"$JP"' -ErrorAction SilentlyContinue).Count; "$c "+[math]::Round(($o.TotalVisibleMemorySize-$o.FreePhysicalMemory)/$o.TotalVisibleMemorySize*100)+" $j"' 2>/dev/null | tr -d '\r' | tail -1)
lnend=$(timeout 60 bash "$BL_ROOT/remote/run.sh" 'Get-ChildItem '"$LJ"' -Filter "jobL*.end" | Sort-Object LastWriteTime | Select-Object -Last 6 | ForEach-Object { $_.BaseName+"@"+$_.LastWriteTime.ToString("HH:mm") }' 2>/dev/null | tr -d '\r' | tr '\n' ' ')
sv=$(timeout 30 ssh "${SK[@]}" "$BL_SERVER" 'l=$(cut -d" " -f1 /proc/loadavg); p=$(pgrep -fc "prove-ref .* (must|medium|full)"); g=$(pgrep -fc "grok --prompt-file"); c=$(pgrep -fc "codex exec"); e=$(ls -t '"$SRV_OUT"'/*.end 2>/dev/null | head -4 | xargs -n1 basename 2>/dev/null | tr "\n" " "); echo "$l $p $g $c | $e"' 2>/dev/null)
cut=$(ls -t "$BL_OUT"/build-runs/cut-*.log 2>/dev/null | head -1); cutline=$(grep -E "rc=|READY" "$cut" 2>/dev/null | tail -1 | cut -c1-110)
echo "== LOAD $now"
echo "this PC   cpu% mem%          : $pc   (keep 15% free)"
echo "PC2       cpu% mem% jobs     : $ln   last ended: $lnend"
echo "server    load proofs grok codex | last ended: $sv   (${BL_SERVER_CORES:-8} cores)"
echo "cut       $(basename "$cut"): $cutline"
echo "== LAND QUEUE (merge oldest first)"; cat "$BL_OUT/land-queue.txt" 2>/dev/null | cut -c1-160
echo "== READY IN TRACKER (top 8, not started)"; bash "$BL_BD" ready 2>/dev/null | grep "^○" | head -8 | cut -c1-110
printf '%s\t%s\t%s\t%s\n' "$now" "$pc" "$ln" "$sv" >> "$BL_DATA/load-log.tsv"
