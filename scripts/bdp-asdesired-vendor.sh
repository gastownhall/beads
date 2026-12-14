#!/usr/bin/env bash
# Regenerate the editable Stage 2 package with the whole-member compiler.
# Usage: scripts/bdp-asdesired-vendor.sh BDP_CHECKOUT LUMEN_CHECKOUT
set -euo pipefail
bdp=${1:?BDP checkout required}
lumen=${2:?Lumen checkout required}
base=d679b5a7a1d617c0e4371e487a8644156c76a09a
compiler=0616804047683c5f6473f86adf902a409390db46
dir=$(dirname "$0")/../internal/httpapi/bdpcatalog/experimental/asdesired
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git -C "$bdp" archive "$base" specs/src/core/core.lumen.md \
  specs/src/packages/{issue/issue,stdlib/stdlib,memory/memory,ops/ops}.lumen.md \
  specs/generated/schema/{core,issue,stdlib,memory,ops,asdesired}.schema.json | tar -x -C "$tmp"
git -C "$lumen" archive "$compiler" python/lumen | tar -x -C "$tmp"
# The editing package is a local design, not an upstream release authority.
python3 - "$dir/asdesired.lumen.md" "$base" >"$tmp/authorities.json" <<'PY'
import hashlib, json, pathlib, sys
revision = hashlib.sha256(pathlib.Path(sys.argv[1]).read_bytes()).hexdigest()
authorities = {name: dict(scope="uri", id="urn:beads:asdesired:" + name, rev=revision)
               for name in ("issue", "stdlib", "memory", "ops")}
authorities["core"] = dict(scope="uri", id="https://github.com/gastownhall/bdp/blob/main/specs/generated/core.md", rev=sys.argv[2])
print(json.dumps(authorities))
PY
PYTHONPATH="$tmp/python" python3 -B -m lumen.backends.asdesired "$tmp/specs/src" "$tmp/out" \
  --authorities "$tmp/authorities.json" --overlay "$dir/asdesired.lumen.md"
cp -f "$tmp"/out/*.json "$tmp"/specs/generated/schema/*.schema.json "$dir/"
(
  cd "$dir"
  echo "commit $base"
  echo "compiler $compiler"
  for file in asdesired.lumen.md *.json; do
    printf 'file %s %s %s\n' "$(shasum -a 256 "$file" | cut -d' ' -f1)" "$file" "$file"
  done
) >"$tmp/PIN"
mv -f "$tmp/PIN" "$dir/PIN"
