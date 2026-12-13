#!/usr/bin/env bash
# bdp-asdesired-vendor.sh — vendor asdesired's generated catalog, EXPERIMENTALLY.
#
# [EXPERIMENTAL] bd serve's BDP surface serves the stdlib and issue operations
# that the asdesired design (gastownhall/bdp#871, branch brianna/asdesired)
# declares, before any bdp checkpoint carries them. This script copies that
# design's generated callables catalog and the JSON Schema bundles its
# parameter types resolve in, byte for byte, from ONE commit of a bdp checkout
# into internal/httpapi/bdpcatalog/experimental/asdesired/, and records the
# commit and every file's sha256 in PIN there. TestExperimentalCatalogMatchesPin
# fails when a vendored file no longer matches PIN.
#
# This is NOT the pinned spec copy: third_party/bdp and scripts/bdp-vendor.sh
# stay at their checkpoint, and nothing here moves them. The RC5 repin
# (OPS-1491) replaces this directory with the checkpoint's own catalog; until
# then, re-pinning to a later commit of the design is one run of this script.
#
# Usage: scripts/bdp-asdesired-vendor.sh BDP_CHECKOUT COMMIT
#   BDP_CHECKOUT  a clone of gastownhall/bdp holding COMMIT
#   COMMIT        the asdesired commit to vendor (a full 40-hex sha)

set -euo pipefail

# The vendored files, at bdp's own paths.
FILES=(
    specs/generated/callables/asdesired.callables.json # the operations, their parameters and types
    specs/generated/schema/asdesired.schema.json       # the types the design declares
    specs/generated/schema/core.schema.json            # Core's types (Scope, ref<T>, Filter, ...)
    specs/generated/schema/issue.schema.json           # the issue package's types
    specs/generated/schema/memory.schema.json          # the memory package's types
    specs/generated/schema/ops.schema.json             # the ops package's types
    specs/generated/schema/stdlib.schema.json          # the stdlib package's types
)

die() {
    echo "bdp-asdesired-vendor: $*" >&2
    exit 1
}

[ "$#" -eq 2 ] || die "usage: scripts/bdp-asdesired-vendor.sh BDP_CHECKOUT COMMIT"
BDP="$1"
COMMIT="$2"
[[ "$COMMIT" =~ ^[0-9a-f]{40}$ ]] || die "COMMIT must be a full 40-hex sha, not '$COMMIT'"
git -C "$BDP" cat-file -e "$COMMIT^{commit}" 2>/dev/null || die "$COMMIT is not a commit in $BDP"

if command -v sha256sum >/dev/null 2>&1; then
    sha256() { sha256sum "$1" | cut -d' ' -f1; }
else
    sha256() { shasum -a 256 "$1" | cut -d' ' -f1; }
fi

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEST="$ROOT/internal/httpapi/bdpcatalog/experimental/asdesired"
rm -rf "$DEST"
mkdir -p "$DEST"

{
    echo "# [EXPERIMENTAL] asdesired's generated catalog, vendored by"
    echo "# scripts/bdp-asdesired-vendor.sh; never edit by hand. Not a bdp"
    echo "# checkpoint: the RC5 repin (OPS-1491) replaces this directory."
    echo "repository https://github.com/gastownhall/bdp"
    echo "pull-request https://github.com/gastownhall/bdp/pull/871"
    echo "branch brianna/asdesired"
    echo "commit $COMMIT"
} >"$DEST/PIN"

for path in "${FILES[@]}"; do
    name="$(basename "$path")"
    git -C "$BDP" show "$COMMIT:$path" >"$DEST/$name" || die "$path does not exist at $COMMIT"
    echo "file $(sha256 "$DEST/$name") $name $path" >>"$DEST/PIN"
done
echo "vendored ${#FILES[@]} files at $COMMIT into ${DEST#"$ROOT"/}"
