#!/usr/bin/env bash
# Run a PowerShell command (string) or a local .ps1 file on the second PC (BL_PC2 = user@host, key BL_PC2_KEY).
# Usage: run.sh 'Get-ChildItem C:\work'      |  run.sh -f script.ps1
# Quoting-safe: the script is sent as UTF-16LE base64 (-EncodedCommand); large scripts go via scp to <its BL_HOME>\tmp.
# Exit code = PowerShell's exit code. Never prompts for a password (BatchMode).
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/paths.sh"
set -uo pipefail
HOST="$BL_PC2"
LTMP=$(bl_remote pc2 BL_HOME | tr / '\\')'\tmp'
SSHOPTS=(-i "$BL_PC2_KEY" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=15)
if [ "${1:-}" = "-f" ]; then
  script="$(cat "$2")"
else
  script="$*"
fi
script="\$ProgressPreference='SilentlyContinue'"$'\n'"$script"
b64="$(printf '%s' "$script" | iconv -f UTF-8 -t UTF-16LE | base64 -w0)"
if [ ${#b64} -lt 7500 ]; then
  exec ssh "${SSHOPTS[@]}" "$HOST" "powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand $b64"
fi
tmp="$(mktemp --suffix=.ps1)"; printf '\xEF\xBB\xBF%s' "$script" > "$tmp"
name="run-$$-$RANDOM.ps1"
WIN="$LTMP"'\'"$name"
ssh "${SSHOPTS[@]}" "$HOST" "if not exist $LTMP mkdir $LTMP" >/dev/null
scp -q "${SSHOPTS[@]}" "$tmp" "$HOST:${LTMP//\\//}/$name"; rm -f "$tmp"
rc=0
ssh "${SSHOPTS[@]}" "$HOST" "powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $WIN" || rc=$?
ssh "${SSHOPTS[@]}" "$HOST" "del $WIN" >/dev/null 2>&1 || true
exit $rc
