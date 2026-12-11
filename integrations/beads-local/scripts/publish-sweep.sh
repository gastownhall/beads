#!/usr/bin/env bash
# publish-sweep.sh [--repo DIR] [--build N] [--sha SHA] [--queue FILE] [--done FILE] [--dry-run]
# Moves every land-queue line whose commit is an ancestor of the published build into land-queue-done.txt.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"
exec python "$S/landqueue.py" sweep "$@"
