#!/usr/bin/env bash
# render-fixture.sh [FOLDER]: builds the status page from the made-up sample project in examples/fixture, into FOLDER
# (default: a new temporary folder). Needs only Python 3: no tracker, no other machine, no network.
# The fixture's project files are copied first, so nothing inside this repository is written.
set -euo pipefail
E=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); ROOT=$(dirname "$E")
W=${1:-$(mktemp -d)}; mkdir -p "$W"; W=$(cd "$W" && pwd)
if command -v cygpath >/dev/null 2>&1; then W=$(cygpath -m "$W"); E=$(cygpath -m "$E"); ROOT=$(cygpath -m "$ROOT"); fi
PY=python; command -v python >/dev/null 2>&1 || PY=python3
rm -rf "$W/project"; cp -r "$E/fixture/project" "$W/project"
export BL_ROOT=$ROOT BL_CONFIG=$E/fixture/config BL_PATHS_MACHINE=this-pc
export BL_HOME=$W/project BL_OUT=$W/project/out BL_DATA=$W/data BL_TRACKER=$W/no-tracker
$PY "$E/make-fixture-data.py" "$BL_DATA" "$BL_OUT"
cp "$E/fixture/build-plan.txt" "$BL_DATA/build-plan.txt"   # the five-build plan cards
$PY "$ROOT/scripts/fill-targets.py" "$E/fixture/targets.json"
$PY "$ROOT/pages/dashboard.py"
$PY "$ROOT/pages/actions-map.py"
echo "open: $BL_DATA/actions-map.html"
