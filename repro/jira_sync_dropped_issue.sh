#!/usr/bin/env bash
# Repro bd-4w4ay7 (GH #8700): `bd jira sync --push` must not report success
# (exit 0, "✓ Jira sync complete") when an issue failed to push.
set -u
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'kill $srv 2>/dev/null; rm -rf "$tmp"' EXIT
unset BEADS_DIR BEADS_DOLT_SERVER_HOST BEADS_DOLT_SERVER_PORT BEADS_DOLT_SERVER_USER BEADS_DOLT_PASSWORD BEADS_DOLT_SERVER_DATABASE BEADS_DB GC_RIG_ROOT
export BD_DISABLE_METRICS=1 DO_NOT_TRACK=1 HOME="$tmp/home" XDG_CONFIG_HOME="$tmp$HOME"
mkdir -p "$HOME"
(cd "$root" && go build -tags gms_pure_go -o "$tmp/bd" ./cmd/bd) || { echo "build failed"; exit 2; }
python3 -I "$root/repro/fake_jira.py" "$tmp/port" & srv=$!
for _ in $(seq 50); do [ -s "$tmp/port" ] && break; sleep 0.1; done
url="http://127.0.0.1:$(cat "$tmp/port")"
mkdir -p "$tmp/ws" && cd "$tmp/ws" && git init -q .
bd() { "$tmp/bd" "$@"; }
bd init --prefix rp --quiet </dev/null >/dev/null 2>&1 || bd init --prefix rp </dev/null || { echo "init failed"; exit 2; }
bd config set jira.url "$url" >/dev/null && bd config set jira.project PROJ >/dev/null || { echo "config failed"; exit 2; }
bd create "Issue that Jira rejects" -p 2 >/dev/null || { echo "create failed"; exit 2; }
export JIRA_URL="$url" JIRA_API_TOKEN=tok JIRA_USERNAME=u JIRA_PROJECT=PROJ
out=$(bd jira sync --push 2>&1); rc=$?
echo "$out"; echo "exit=$rc"
if [ $rc -eq 0 ] || grep -q "Jira sync complete" <<<"$out"; then
  echo "FAIL: push of 1 issue failed in Jira but bd jira sync reported success (exit=$rc)"
  exit 1
fi
echo "PASS: failed push surfaced as a sync failure"
