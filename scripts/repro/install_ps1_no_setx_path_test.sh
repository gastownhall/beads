#!/usr/bin/env bash
# Repro for bd-r88rit (#8706): install.ps1 must not tell users to run
# `setx PATH "$Env:PATH;<dir>"`. setx truncates values over 1024 chars
# (silently dropping the appended bd dir) and copies the merged
# machine+user PATH into the user PATH.
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
if hits="$(grep -n -i 'setx[[:space:]]\+PATH' "$root/install.ps1")"; then
  echo "FAIL: install.ps1 still suggests setx PATH:" >&2
  echo "$hits" >&2
  exit 1
fi
echo "PASS: install.ps1 does not suggest setx PATH"
