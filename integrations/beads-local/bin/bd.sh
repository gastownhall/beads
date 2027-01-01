#!/usr/bin/env bash
# Beads Local tracker wrapper (Beads 1.3.4). Every caller uses this; never call bin/bd.exe in the tracker folder directly.
# Metrics off, no remote adoption, user profile redirected into <tracker folder>/home.
# Set BEADS_ACTOR=<your branch or job name> before calling, so claims show who holds what.
# The tracker folder is BL_TRACKER (environment, or this machine's file in config/machines/).
if [ -z "${BL_TRACKER:-}" ]; then . "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../scripts/paths.sh" || exit 2; fi
T=${BL_TRACKER:?BL_TRACKER is not set (config/machines/this-pc.env)}
[ -x "$T/bin/bd.exe" ] || [ -x "$T/bin/bd" ] || { echo "bd.sh: no bd program in $T/bin (run bin/fetch-beads.sh; see README.md)" >&2; exit 2; }
win() { if command -v cygpath >/dev/null 2>&1; then cygpath -w "$1"; else printf '%s' "$1"; fi; }
export BD_DISABLE_METRICS=1 DO_NOT_TRACK=1 BD_NO_REMOTE_ADOPT=1 BD_NON_INTERACTIVE=1
unset BD_OTEL_ENABLED BD_OTEL_METRICS_URL BD_OTEL_LOGS_URL BD_OTEL_STDOUT
export BEADS_DIR="$T/.beads"
export HOME="$T/home" USERPROFILE="$(win "$T/home")" APPDATA="$(win "$T/home/AppData/Roaming")" LOCALAPPDATA="$(win "$T/home/AppData/Local")"
export XDG_CONFIG_HOME="$T/home/.config" XDG_DATA_HOME="$T/home/.local/share" XDG_CACHE_HOME="$T/home/.cache"
export GIT_CONFIG_GLOBAL="$T/home/.gitconfig" GIT_CONFIG_NOSYSTEM=1
export TMP="$(win "$T/home/tmp")" TEMP="$(win "$T/home/tmp")"
export BEADS_ACTOR="${BEADS_ACTOR:-lead}"
# init: always inside the tracker folder (never the caller's folder: Beads would write agent files and git hooks into it
# and adopt that folder's git remote as the database's sync remote), with no agent files and no hooks.
if [ "${1:-}" = init ]; then shift
  # inside a git repository that has a remote, Beads 1.3.4 takes that remote as sync.remote even with BD_NO_REMOTE_ADOPT=1
  [ -z "$(git -C "$T" remote 2>/dev/null)" ] || { echo "bd.sh: REFUSED: $T is inside a git repository with a remote; Beads would adopt it as the database's sync remote. Put the tracker folder outside any git repository." >&2; exit 2; }
  mkdir -p "$T/home/tmp"; cd "$T" || exit 2; git config --file "$T/home/.gitconfig" beads.role maintainer; set -- init --skip-agents --skip-hooks --non-interactive "$@"; fi
if [ -x "$T/bin/bd.exe" ]; then exec "$T/bin/bd.exe" "$@"; else exec "$T/bin/bd" "$@"; fi
