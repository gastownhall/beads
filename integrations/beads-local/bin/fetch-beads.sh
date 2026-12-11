#!/usr/bin/env bash
# fetch-beads.sh [--source]: gets the Beads this layer was written and measured against. Nothing of Beads is in this
# repository: Beads is its authors' work (MIT, see THIRD-PARTY.md); this layer only wraps it.
#   upstream  https://github.com/steveyegge/beads   version v1.3.4   commit 7ef2fd05e
# Without an argument it prints where to get the released program and where to put it. With --source it clones the
# source at that tag into <tracker>/src/beads (for bin/build-local.ps1) and checks the commit.
# Nothing is downloaded or run unless you start this script yourself.
set -euo pipefail
UP=https://github.com/steveyegge/beads; TAG=v1.3.4; COMMIT=7ef2fd05e
if [ -z "${BL_TRACKER:-}" ]; then . "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../scripts/paths.sh"; fi
T=${BL_TRACKER:?BL_TRACKER is not set (config/machines/this-pc.env)}
mkdir -p "$T/bin" "$T/home/tmp"
if [ "${1:-}" = "--source" ]; then
  [ -d "$T/src/beads/.git" ] || git clone --branch "$TAG" --depth 1 "$UP.git" "$T/src/beads"
  got=$(git -C "$T/src/beads" rev-parse --short=9 HEAD)
  [ "$got" = "$COMMIT" ] || { echo "fetch-beads: $T/src/beads is at $got, expected $COMMIT ($TAG)" >&2; exit 1; }
  git -C "$T/src/beads" remote set-url --push origin DISABLED-never-push
  echo "source at $T/src/beads ($TAG, $got). Build: pwsh -File bin/build-local.ps1 -Tracker \"$T\" -Out \"$T/bin/bd.exe\""
  exit 0
fi
cat <<EOF
Beads $TAG (commit $COMMIT) is not shipped here. Get the program one of two ways:
  1. the release for your system from $UP/releases/tag/$TAG
     (check the published checksum), and put bd.exe (Windows) or bd (Linux, macOS) into:  $T/bin/
  2. build it yourself:  bash bin/fetch-beads.sh --source   then bin/build-local.ps1 (needs Go and gcc; docs/CHANGES.md)
Then, once, through the wrapper only:  bash bin/bd.sh init -p <short prefix>   (see README.md, quick start)
EOF
