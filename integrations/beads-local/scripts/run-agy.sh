#!/usr/bin/env bash
# run-agy.sh NAME BASE_REF ACTION BRIEF — an Antigravity CLI (agy) job on THIS computer (owner 9 Dec: Antigravity is the main worker).
# Builds in a fresh worktree $AGY_WT/agy-NAME from BASE_REF (fetched from the job server's repo), on branch claude/agy-NAME.
# The brief is copied into the worktree as JOB-BRIEF.md (outside git) and agy is told to read it, so no prompt length limit applies.
# When agy exits: commits are pushed to the job server, the reply goes to the server's runs/agy-NAME.md and the exit to
# runs/agy-NAME.end, so the normal collection (sync round) picks the job up like any server job.
# Settings (project.env): AGY_EXE, AGY_MODEL (default gemini-4-neon-high), AGY_REPO (a local clone to make worktrees from),
# AGY_WT (folder for job worktrees), AGY_NODE_MODULES (node_modules folder to link), BL_SERVER, BL_SERVER_JOBS, BL_SSH_KEY.
set -u
S=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd); . "$S/paths.sh"
NAME=$1; BASE=$2; ACT=${3:-}; BRIEF=$4
EXE=${AGY_EXE:-agy}; case ${JOB_SIZE:-M} in S) e=low;; L) e=high;; *) e=medium;; esac; MODEL=${AGY_MODEL_BASE:-gemini-4-neon}-$e;   # owner 9 Dec: effort by job size (S low, M medium, L high)
 WT=${AGY_WT:?set AGY_WT}; REPO=${AGY_REPO:?set AGY_REPO}
SV=$BL_SERVER; SJ=${BL_SERVER_JOBS:-jobs}; SK=(-i "${BL_SSH_KEY/#\~/$HOME}" -o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=15)
W=$WT/agy-$NAME; L=$WT/agy-$NAME.log; mkdir -p "$WT"
export GIT_SSH_COMMAND="ssh ${SK[*]}" GIT_LFS_SKIP_PUSH=1   # the job key for fetch and push to the job server
git -C "$REPO" fetch -q "${BL_SERVER_GIT:-$SV:${BL_SERVER_REPO:-$SJ/repo.git}}" "$BASE" 2>>"$L" || { echo "run-agy.sh: cannot fetch $BASE" >&2; exit 1; }
BASE_SHA=$(git -C "$REPO" rev-parse FETCH_HEAD 2>>"$L") || { echo "run-agy.sh: cannot resolve $BASE" >&2; exit 1; }
[ -d "$W" ] || git -C "$REPO" worktree add -q -b "claude/agy-$NAME" "$W" FETCH_HEAD 2>>"$L" || { echo "run-agy.sh: cannot make $W" >&2; exit 1; }
if ! git -C "$W" merge-base --is-ancestor "$BASE_SHA" HEAD 2>/dev/null; then
  _head=$(git -C "$W" rev-parse --short HEAD 2>/dev/null || echo unknown)
  echo "run-agy.sh: REFUSED: worktree $W HEAD ($_head) does not contain base $BASE (${BASE_SHA:0:9})" >&2
  exit 2
fi
[ -n "${AGY_NODE_MODULES:-}" ] && [ ! -e "$W/node_modules" ] && powershell -NoProfile -Command "New-Item -ItemType Junction -Path '$(cygpath -w "$W/node_modules")' -Target '$(cygpath -w "$AGY_NODE_MODULES")' | Out-Null"   # remove the junction (rm the link) before removing the worktree
cp "$BRIEF" "$W/JOB-BRIEF.md"; X=$(git -C "$W" rev-parse --git-path info/exclude); case $X in /*|[A-Za-z]:*) ;; *) X=$W/$X;; esac; mkdir -p "$(dirname "$X")"
grep -qx "JOB-*.md" "$X" 2>/dev/null || echo "JOB-*.md" >> "$X"
# the full context (owner 9 Dec): the standing job rules beside the brief; AGY_CONTEXT = files copied in as JOB-CONTEXT-<name>
for c in ${AGY_CONTEXT:-}; do [ -f "$c" ] && cp "$c" "$W/JOB-CONTEXT-$(basename "$c")"; done
PRIV=${BL_PRIVATE_NAMES:-client}; P="You are job agy-$NAME (action $ACT). First read CLAUDE.md and every JOB-CONTEXT-*.md file in the current folder (the standing rules for every job), then read JOB-BRIEF.md in full and do everything it says, then end with the report it asks for. Your git branch is claude/agy-$NAME; commit your work on it. Never read or copy client drawings or libraries (anything matching: $PRIV): this job may use made-up data only."
( cd "$W" && BEADS_ACTOR=agy-$NAME "$EXE" -p "$P" --model "$MODEL" --dangerously-skip-permissions > "$WT/agy-$NAME.md" 2>>"$L"; rc=$?
  git -C "$W" push -q "${BL_SERVER_GIT:-$SV:${BL_SERVER_REPO:-$SJ/repo.git}}" "HEAD:refs/heads/claude/agy-$NAME" 2>>"$L"
  scp -q "${SK[@]}" "$WT/agy-$NAME.md" "$SV:$SJ/runs/agy-$NAME.md"; echo "exit $rc" > "$WT/agy-$NAME.end"
  scp -q "${SK[@]}" "$WT/agy-$NAME.end" "$SV:$SJ/runs/agy-$NAME.end" ) >/dev/null 2>&1 &
echo "agy-$NAME $!" >> "$WT/pids.log"
echo "started agy-$NAME in $W"
