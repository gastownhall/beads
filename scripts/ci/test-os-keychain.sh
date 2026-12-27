#!/usr/bin/env bash
# Run bd's named-remote login stores natively on macOS or Windows: the keychain
# and file-store tests, then one round trip through the runner's own OS
# keychain (the macOS Keychain or the Windows Credential Manager).
# Direct invocation: bash scripts/ci/test-os-keychain.sh macOS|Windows
# Keep this compatible with macOS Bash 3.2: no empty arrays under set -u.
set -euo pipefail

case "${1:-}" in
    macOS) expected_os=darwin ;;
    Windows) expected_os=windows ;;
    *) echo 'Expected one native host: macOS or Windows' >&2; exit 1 ;;
esac
[[ $# -eq 1 ]] || { echo 'Expected exactly one native host' >&2; exit 1; }

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$repo_root"
# shellcheck source=../../.buildflags
source "$repo_root/.buildflags"
go_executable="$(command -v go)"
[[ "$go_executable" = /* && -x "$go_executable" ]] || {
    echo 'Go must resolve to an absolute executable' >&2; exit 1;
}
host_info="$("$go_executable" env GOHOSTOS GOOS)"
[[ "$host_info" = "$expected_os"$'\n'"$expected_os" ]] || {
    echo "Expected native $expected_os Go host and target" >&2; exit 1;
}

# The store tests, which use go-keyring's mock or stand-in keychains and a
# temporary file store, and must pass here.
stores=(
    TestBoundedStoreAnswersWhenTheKeychainHangs
    TestLayeredStoreFallsBackToTheFileStore
    TestLayeredStorePrefersTheKeychain
    TestLayeredStoreConfirmsKeychainChanges
    TestLayeredDeleteFailsClosed
    TestFileStoreLoginsNeverAskTheKeychain
    TestKeychainStoreThroughGoKeyring
    TestHungKeychainCostsOneTimeoutPerProcess
    TestTokenTooLargeForTheKeychain
    TestNamedRemoteKeyring
    TestNamedRemoteTokenFile
    TestProvidersUnavailableWithoutOwnerChecks
)
# Mode bits mean nothing on Windows, where the profile's ACL keeps the file
# store private: this one must skip there and pass on macOS.
mode_test=TestFileStoreRefusesAFileOthersCanRead
# The round trip through the runner's keychain, opted in below.
real=TestRealKeychainRoundTrip

# Every name must be declared in ./cmd/bd, so a renamed or removed test fails
# this lane instead of silently dropping out of the selector. Before the
# named-remote stores exist on this branch, none is declared and there is
# nothing to run.
declared=0
missing=''
for test_name in "${stores[@]}" "$mode_test" "$real"; do
    if grep -Eq "^func $test_name\(" cmd/bd/*_test.go; then
        declared=$((declared + 1))
    else
        missing="$missing $test_name"
    fi
done
if [[ $declared -eq 0 ]]; then
    echo 'The named-remote login stores are not on this branch; nothing to run.'
    exit 0
fi
if [[ -n "$missing" ]]; then
    echo "Not declared in cmd/bd:$missing" >&2
    exit 1
fi

log="$(mktemp)"
trap 'rm -f "$log"' EXIT

# run_tests SELECTOR runs the named tests of ./cmd/bd into $log and fails on
# any failure.
run_tests() {
    local status=0
    "$go_executable" test -v -count=1 -timeout 5m -run "^($1)$" ./cmd/bd >"$log" 2>&1 || status=$?
    cat "$log"
    [[ $status -eq 0 ]] || exit "$status"
    if grep -Eq -- '^[[:space:]]*--- FAIL:' "$log"; then
        echo 'A login store test failed' >&2
        exit 1
    fi
}

# expect RESULT NAME requires exactly one top-level RESULT (PASS or SKIP)
# line for NAME in $log.
expect() {
    local count
    count="$(grep -Ec -- "^--- $1: $2( |$)" "$log" || true)"
    [[ "$count" = 1 ]] || {
        echo "Expected exactly one $1 for $2, got $count" >&2
        exit 1
    }
}

selector="$(IFS='|'; echo "${stores[*]}")|$mode_test"
run_tests "$selector"
for test_name in "${stores[@]}"; do
    expect PASS "$test_name"
done
if [[ "$expected_os" = windows ]]; then
    expect SKIP "$mode_test"
    want_skips=1
else
    expect PASS "$mode_test"
    want_skips=0
fi
skips="$(grep -Ec -- '^[[:space:]]*--- SKIP:' "$log" || true)"
[[ "$skips" = "$want_skips" ]] || {
    echo "Expected $want_skips skipped login store tests, got $skips" >&2
    exit 1
}

# The real keychain: a random service name, removed at the end, and the size
# boundary the README states for this OS.
export BD_TEST_REAL_KEYCHAIN=1
run_tests "$real"
expect PASS "$real"
