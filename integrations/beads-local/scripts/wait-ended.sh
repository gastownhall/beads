#!/usr/bin/env bash
# wait-ended.sh [--peek]: thin reader for alerts written by the sync loop (scripts/alerts.py -> alerts.txt).
# Prints unseen alerts, marks them seen (unless --peek), and exits immediately.
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"
exec python "$S/alerts.py" read "$@"
