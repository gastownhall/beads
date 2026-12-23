#!/usr/bin/env bash
set -euo pipefail

# Report when the Dolt release bd pins is behind the newest Dolt release.
#
# bd links the Dolt engine into its own binary (go.mod's dolthub/dolt/go), so
# embedded mode runs exactly the pinned engine whatever `dolt` is on PATH,
# while package managers keep that standalone CLI current. Nothing else notices
# when the pin falls behind, so a fixed Dolt bug stays live in every embedded
# workspace. TestEmbeddedDoltEngineMatchesPinnedCLI holds the embedded engine
# and tools/bazel/dolt.bzl's DOLT_VERSION to one release, so reading
# DOLT_VERSION reads the embedded engine too.
#
# Exits 1 when a stable Dolt release newer than the pin has been out for at
# least DOLT_PIN_GRACE_DAYS days (default 14, time to run the pin measurement
# in docs/architecture/dolt.md), 0 otherwise. Raising the pin is still gated
# on that measurement; this only says that it is due.
#
# Needs curl and jq. Set GH_TOKEN (or GITHUB_TOKEN) to avoid the anonymous
# GitHub API rate limit.

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
grace_days="${DOLT_PIN_GRACE_DAYS:-14}"
case "$grace_days" in
  '' | *[!0-9]*)
    printf 'DOLT_PIN_GRACE_DAYS must be a whole number of days, got %q\n' "$grace_days" >&2
    exit 2
    ;;
esac

pinned="$(sed -n 's/^DOLT_VERSION = "\([0-9]*\.[0-9]*\.[0-9]*\)"$/\1/p' "$repo_root/tools/bazel/dolt.bzl")"
if [[ -z "$pinned" ]]; then
  echo "check-dolt-pin-freshness: DOLT_VERSION not found in tools/bazel/dolt.bzl" >&2
  exit 2
fi

token="${GH_TOKEN:-${GITHUB_TOKEN:-}}"
auth=()
if [[ -n "$token" ]]; then
  auth=(-H "Authorization: Bearer $token")
fi

# The releases list, not releases/latest: /latest resolves to the most
# recently created release, which can be a lower version than another
# (docs/architecture/dolt.md, "Which Dolt version to install").
releases="$(curl -fsSL "${auth[@]+"${auth[@]}"}" -H 'Accept: application/vnd.github+json' \
  'https://api.github.com/repos/dolthub/dolt/releases?per_page=100')"

now="$(date -u +%s)"
newer="$(printf '%s' "$releases" | jq -r --arg pinned "$pinned" --argjson now "$now" --argjson grace "$grace_days" '
  def ver: ltrimstr("v") | split(".") | map(tonumber? // -1);
  [ .[]
    | select(.draft | not) | select(.prerelease | not)
    | select(.tag_name | test("^v[0-9]+\\.[0-9]+\\.[0-9]+$"))
    | select((.tag_name | ver) > ($pinned | ver))
    | . + {age_days: (($now - (.published_at | fromdateiso8601)) / 86400 | floor)}
  ]
  | sort_by(.tag_name | ver) | reverse
  | map("\(.tag_name | ltrimstr("v")) \(.age_days)")
  | .[]')"

if [[ -z "$newer" ]]; then
  echo "Dolt pin $pinned is the newest stable Dolt release."
  exit 0
fi

count="$(printf '%s\n' "$newer" | wc -l | tr -d ' ')"
latest="$(printf '%s\n' "$newer" | head -1)"
latest_version="${latest% *}"
oldest_age="$(printf '%s\n' "$newer" | awk '{print $2}' | sort -n | tail -1)"

if ((oldest_age < grace_days)); then
  echo "Dolt pin $pinned is $count release(s) behind $latest_version; the oldest of them is $oldest_age day(s) old, inside the $grace_days-day grace period."
  exit 0
fi

msg="bd embeds Dolt $pinned, $count stable release(s) behind Dolt $latest_version; the oldest has been out $oldest_age days. Embedded mode runs the pinned engine whatever dolt CLI users have installed, so fixes in those releases do not reach embedded workspaces. Run the pin measurement in docs/architecture/dolt.md against $latest_version and raise the pins together (go.mod, tools/bazel/dolt.bzl, scripts/ci/install-dolt.sh, the container image)."
if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
  echo "::error title=Dolt pin behind::$msg"
fi
echo "$msg" >&2
exit 1
