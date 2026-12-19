#!/usr/bin/env bash
# F4.3/F7b: populate the non-race GOCACHE (GOCACHE must already point at the
# restored/to-be-saved cache dir when this runs) with the compiled test
# binaries pr-preflight-platforms' and check-doc-freshness-platforms' legs
# need, without running any of the tests themselves (-o /dev/null, no
# Dolt/test-env setup required).
#
# Shared by every non-race seeder so they can never drift apart (F7b spec 4.2):
#   - main.yml's test-windows (Windows non-race save)
#   - main.yml's blacksmith-macos-go-build-cache (macOS non-race save: its
#     github leg the fork/Dependabot path of pr.yml's macOS legs, its
#     blacksmith leg the same-repo-PR path)
#
# Package list mirrors exactly what pr.yml's check-doc-freshness-platforms and
# pr-preflight-platforms legs compile on every OS:
#   - ./cmd/bd (TestGeneratedHookProcessBoundary, TestHookWorkRun)
#   - ./scripts, untagged (TestPRPreflight*, TestTestScriptPrebuiltBinaryContract)
#   - ./scripts, integration+gms_pure_go (TestDocFreshness*, TestRequiredSuiteContract)
#   - ./scripts/gitattributespolicy, integration+gms_pure_go
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"

cd "$REPO_ROOT"

go test -tags gms_pure_go -c -o /dev/null ./cmd/bd
go test -tags gms_pure_go -c -o /dev/null ./scripts
go test '-tags=integration,gms_pure_go' -c -o /dev/null ./scripts
go test '-tags=integration,gms_pure_go' -c -o /dev/null ./scripts/gitattributespolicy

# pr-preflight-platforms' Windows-only "Exercise credential command fixtures on
# Windows" step tests these with CGO_ENABLED=0, which the Windows runner's
# default (CGO_ENABLED=1, gcc on PATH) does not build.
if [[ "$(go env GOOS)" == windows ]]; then
    for pkg in ./internal/testutil/credentialcmd ./internal/creds ./internal/storage/dolt; do
        CGO_ENABLED=0 go test -tags gms_pure_go -c -o /dev/null "$pkg"
    done
fi
