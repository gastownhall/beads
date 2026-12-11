#!/usr/bin/env bash
# autostart.sh: starts queued jobs (out/job-queue/NN-name.md, oldest first) while a builder has free slots, so machines are
# never idle while ready briefs wait (owner 9 Dec). A brief's first line: <!-- queue: builder=grok name=X action=A1 size=S why=".." base=B [wt=<worker folder>] -->
# Slots: MAX_GROK (5) MAX_ASTRA (3) MAX_PC2 (1, builder name BL_PC2_NAME). Started briefs move to job-queue/started/. Writes job-queue/LOW when
# fewer than QUEUE_LOW (4) ready briefs are left: the waiter tells the lead to write more. Run by sync-loop.sh every 3 min.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"; cd "$BL_DATA" || exit 1
Q="${BL_QUEUE:-$BL_DATA/job-queue}"; mkdir -p "$Q/started"
declare -A MAX=([grok]=${MAX_GROK:-5} [astra]=${MAX_ASTRA:-3} [opus]=${MAX_OPUS:-3} [agy]=${MAX_AGY:-2} [agys]=${MAX_AGYS:-3} [${BL_PC2_NAME:-pc2}]=${MAX_PC2:-${MAX_WIN:-1}})
# files each live non-check server build job has changed so far (committed since base plus uncommitted), refreshed once per run;
# only inspects worktrees of currently running non-check server jobs (fast; ignores old scratch worktrees and read-only reviews)
LIVE_SRV=$(awk -F'\t' '$2=="server" && $8~/^(running|started)$/ && $4!~/^(rv|rev|ts)-/ {print $3"-"$4}' jobs.tsv 2>/dev/null | sort -u | tr '\n' ' ')
LIVEFILES=$([ -n "$JOB_HOST" ] && [ -n "$LIVE_SRV" ] && ssh -o BatchMode=yes -o ConnectTimeout=15 "$JOB_HOST" "W=${JOB_WT:-jobs/wt} R=${JOB_RUNS:-jobs/runs} B=${JOB_BASE_REF:-refs/heads/main} JOBS='$LIVE_SRV' bash -s" <<'SH' 2>/dev/null
for n in $JOBS; do w=~/$W/$n; [ -d "$w" ] || continue; [ -e ~/$R/$n.end ] && continue; b=$(for t in $(git -C "$w" for-each-ref --sort=-creatordate --format="%(refname)" "${B%-*}-*" | head -15) $B; do git -C "$w" merge-base --is-ancestor $t HEAD 2>/dev/null && { git -C "$w" rev-parse $t; break; }; done); [ -n "$b" ] || b=$(git -C "$w" merge-base HEAD $B 2>/dev/null) || continue   # the newest base build this branch contains, not a fixed one
  { git -C "$w" diff --name-only $b; git -C "$w" status --porcelain | cut -c4-; } | sort -u | sed "s|^|$n |"; done
SH
)
printf "%s\n" "$LIVEFILES" > "$Q/.livefiles"   # autostart_plan.py and selfcheck.py both read it (overlap between running jobs)
live(){ awk -F'\t' -v b="$1" '$8~/^(running|started)$/ && $3==b' jobs.tsv | wc -l; }

# Evaluate all queued briefs in one Python pass (open foundations, deps, land queue, and live files computed once per round)
while IFS=$'\x1f' read -r f b name act base wt size why model layer; do
  [ -n "$f" ] || continue
  [ -n "$DRY" ] && { echo "autostart DRY: would start $name ($act on $b, layer ${layer:-feature})"; continue; }
  jm="$model"; [ "$jm" = neon ] && jm="neon_${size:-M}"; [ -z "$jm" ] && [ -n "$wt" ] && jm=hard
  out=$(env JOB_SIZE="$size" JOB_SIZE_WHY="$why" JOB_MODEL="$jm" JOB_BASE="$base" bash "$S/job.sh" start "$b" "$name" "$act" "${wt:-$base}" "$f" 2>&1 | tail -1)
  echo "autostart $(date +%H:%M): $name ($act on $b): $out"
  # match both bare name and PC2 "job"-prefixed name; check that job.sh did not record FAILED-TO-START
  ok=$(awk -F"	" -v n="$name" '($4==n || $4=="job"n) && $8!="FAILED-TO-START"{r=$4} END{print r}' jobs.tsv)
  if [ -n "$ok" ]; then
    rm -f "$Q/.retry-$name" "$Q/.why-$name"
    mv "$f" "$Q/started/"
    python - "$ok" "$Q/started/$(basename "$f")" jobs.tsv <<'PY'
import sys
name, newp, tsv = sys.argv[1], sys.argv[2], sys.argv[3]
lines = open(tsv, encoding="utf-8", errors="replace").read().splitlines()
out = []
for l in lines:
    c = l.split("\t")
    if len(c) >= 8 and c[3] == name: c[6] = newp; l = "\t".join(c)
    out.append(l)
open(tsv, "w", encoding="utf-8", newline="\n").write("\n".join(out) + ("\n" if out else ""))
PY
  else
    if printf '%s' "$out" | grep -qiE "wrong-base|does not contain base"; then
      rm -f "$Q/.retry-$name"
      echo "autostart: $name stopped (wrong base): $out" > "$Q/.why-$name"
      mv "$f" "$f.wrong-base.failed"
    else
      tries=0; [ -f "$Q/.retry-$name" ] && tries=$(cat "$Q/.retry-$name" 2>/dev/null)
      tries=$(( ${tries:-0} + 1 ))
      max_tries=${MAX_START_RETRIES:-3}
      if [ "$tries" -lt "$max_tries" ]; then
        echo "$tries" > "$Q/.retry-$name"
        echo "autostart: $name failed to start (attempt $tries/$max_tries): $out" > "$Q/.why-$name"
      else
        note=$(printf '%s' "$out" | sed 's/^job\.sh: REFUSED: //; s/^job\.sh: //' | tr '[:upper:]' '[:lower:]' | sed 's/[^a-z0-9]/-/g; s/-\+/-/g; s/^-//; s/-$//' | cut -c1-40)
        [ -n "$note" ] || note="start-failed"
        rm -f "$Q/.retry-$name"
        echo "autostart: $name failed to start after $tries attempts: $out" > "$Q/.why-$name"
        mv "$f" "$f.$note.failed"
      fi
    fi
  fi
  sleep 2
done < <(python "$S/autostart_plan.py" "$Q" jobs.tsv "$Q/.livefiles")

left=$(ls "$Q"/*.md 2>/dev/null | wc -l)
if [ "$left" -lt "${QUEUE_LOW:-4}" ]; then [ -f "$Q/LOW" ] || echo "$left" > "$Q/LOW"; else rm -f "$Q/LOW"; fi
# free slots with no brief queued for that builder: ask the lead for briefs
need=""; for b in "${!MAX[@]}"; do free=$(( ${MAX[$b]} - $(live "$b") )); [ "$free" -gt 0 ] || continue
  grep -l "builder=$b " "$Q"/*.md >/dev/null 2>&1 || need+="$b: $free free slot(s), no brief queued; "; done
if [ -n "$need" ]; then [ "$(cat "$Q/NEED" 2>/dev/null)" = "$need" ] || echo "$need" > "$Q/NEED"; else rm -f "$Q/NEED" "$Q/NEED.told"; fi
