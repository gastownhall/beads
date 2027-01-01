#!/usr/bin/env bash
# Copy a local file or folder to the second PC (BL_PC2) as a tar stream (fast, keeps the tree).
# Usage: push.sh <local file|folder> <remote dir, e.g. C:\work\tmp> [--as NAME] [extra GNU tar args, e.g. --exclude=.cache]
#   Result: <remote dir>\<basename or NAME>. The remote dir is created. Existing files are overwritten.
#   --as NAME renames the top item on the remote (the folder or file is put under that name).
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/paths.sh"
set -uo pipefail
HOST="$BL_PC2"
SSHOPTS=(-i "$BL_PC2_KEY" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=15)
[ $# -ge 2 ] || { echo "usage: push.sh <local> <remote dir> [--as NAME] [tar args]" >&2; exit 2; }
src="${1%/}"; dst="$2"; shift 2
name="$(basename "$src")"
xform=()
if [ "${1:-}" = "--as" ]; then xform=(--transform "s|^$(printf '%s' "$name" | sed 's/[.[\*^$|]/\\&/g')|$2|"); shift 2; fi
[ -e "$src" ] || { echo "no such local path: $src" >&2; exit 2; }
dst="${dst//\//\\}"
ssh "${SSHOPTS[@]}" "$HOST" "if not exist \"$dst\" mkdir \"$dst\"" || exit 1
start=$(date +%s)
tar -c -f - -C "$(dirname "$src")" "${xform[@]}" "$@" -- "$name" \
  | ssh "${SSHOPTS[@]}" "$HOST" "tar -x -f - -C \"$dst\""
rc=$?
echo "push: $src -> $dst ($(( $(date +%s) - start )) s, rc=$rc)" >&2
exit $rc
