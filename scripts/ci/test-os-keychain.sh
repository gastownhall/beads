#!/usr/bin/env bash
# Run bd's named-remote login stores natively on macOS or Windows: the keychain
# and file-store tests, then one round trip through the OS keychain (the macOS
# Keychain or the Windows Credential Manager). On macOS the round trip runs in
# a temporary, unlocked keychain this script creates and deletes, not in the
# runner's login keychain: CI proves bd's round trip through Keychain
# Services, not the state of whatever login keychain a runner has.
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
# this lane instead of silently dropping out of the selector.
missing=''
for test_name in "${stores[@]}" "$mode_test" "$real"; do
    grep -Eq "^func $test_name\(" cmd/bd/*_test.go || missing="$missing $test_name"
done
if [[ -n "$missing" ]]; then
    echo "Not declared in cmd/bd:$missing" >&2
    exit 1
fi

# The throwaway macOS keychain (use_throwaway_keychain), and the user's
# keychain settings it stands in for until exit (restore_keychains).
keychain_dir=''
keychain=''
keychain_created=0
saved_default=''
saved_search=()
search_changed=0
default_changed=0

# keychain_paths prints the bare paths of a security(1) keychain listing,
# which puts each path in double quotes on an indented line of its own.
keychain_paths() {
    sed -n -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e 's/^"\(.*\)"$/\1/' -e '/./p'
}

# first_path prints the first path of a keychain listing. It reads the whole
# listing, so nothing upstream is cut off.
first_path() {
    keychain_paths | sed -n '1p'
}

# physical_path prints PATH with every symbolic link in its directory
# resolved, the form compared against what security(1) reports.
physical_path() {
    local dir
    dir="$(cd "$(dirname "$1")" 2>/dev/null && pwd -P)" || return 1
    printf '%s/%s\n' "$dir" "$(basename "$1")"
}

# use_throwaway_keychain gives the round trip a keychain of its own: a CI
# runner's login keychain can be locked with no one there to unlock it, and
# then security(1) waits on its unlock dialog until bd's keychain timeout.
# The new keychain has a random password that is never printed, never locks
# by itself, is unlocked, and becomes the user's default keychain and the
# whole of the user's keychain search list. The round trip makes three
# lookups that find nothing (a read before the save, a read after the
# removal, and a second removal), and with the login keychain still in the
# list a lookup could fall through to it and wait on its unlock dialog.
#
# go-keyring v0.2.9 runs security(1) without naming a keychain. Set feeds
# `add-generic-password -U -s SERVICE -a ACCOUNT -w DATA` to `security -i`,
# Get runs `find-generic-password -s SERVICE -wa ACCOUNT`, and Delete runs
# `delete-generic-password -s SERVICE -a ACCOUNT`. With no keychain named,
# security(1) adds an item to the default keychain, and finds or deletes one
# by searching the keychain search list, so every call reaches the throwaway
# keychain. The add passes no -T, so the item trusts the application that
# created it, security(1) itself, which is also what reads and deletes it:
# no access dialog stands in the way, and no partition list needs setting.
use_throwaway_keychain() {
    local listing line password current
    listing="$(security list-keychains -d user)"
    while IFS= read -r line; do
        if [[ -n "$line" ]]; then
            saved_search+=("$line")
        fi
    done <<<"$(printf '%s\n' "$listing" | keychain_paths)"
    # With no default keychain, security(1) exits nonzero, and there is no
    # default to restore.
    saved_default="$(security default-keychain -d user 2>/dev/null | first_path || true)"

    keychain_dir="$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/bd-keychain.XXXXXX")"
    keychain="$(physical_path "$keychain_dir/bd-test.keychain-db")"
    # The password reaches security(1) on its command line, as in every CI
    # keychain recipe; it guards test canaries for the length of one step.
    password="$(openssl rand -hex 16)"
    # Restoring the saved search list is safe at any point, and also undoes
    # a create-keychain that adds the new keychain to it.
    search_changed=1
    security create-keychain -p "$password" "$keychain"
    keychain_created=1
    # No -l, -u or -t: the keychain never locks by itself.
    security set-keychain-settings "$keychain"
    security unlock-keychain -p "$password" "$keychain"
    security list-keychains -d user -s "$keychain"
    default_changed=1
    security default-keychain -d user -s "$keychain"

    current="$(security default-keychain -d user | first_path)"
    if [[ "$(physical_path "$current" || true)" != "$keychain" ]]; then
        echo "security(1) reports the default keychain as $current, not the throwaway keychain" >&2
        exit 1
    fi
    current="$(security list-keychains -d user | first_path)"
    if [[ "$(physical_path "$current" || true)" != "$keychain" ]]; then
        echo "security(1) lists $current in the keychain search list, not the throwaway keychain" >&2
        exit 1
    fi
}

# restore_keychains puts the user's default keychain and keychain search list
# back as use_throwaway_keychain found them, and deletes the throwaway
# keychain. It runs on exit, however the script ends, and says what it could
# not restore.
restore_keychains() {
    if [[ $default_changed -eq 1 && -n "$saved_default" ]]; then
        security default-keychain -d user -s "$saved_default" || echo 'Could not restore the default keychain' >&2
    fi
    if [[ $search_changed -eq 1 ]]; then
        security list-keychains -d user -s ${saved_search[@]+"${saved_search[@]}"} || echo 'Could not restore the keychain search list' >&2
    fi
    if [[ $keychain_created -eq 1 ]]; then
        security delete-keychain "$keychain" || echo 'Could not delete the throwaway keychain' >&2
    fi
    if [[ -n "$keychain_dir" ]]; then
        rm -rf "$keychain_dir" || true
    fi
    # A second call has nothing left to do.
    default_changed=0
    search_changed=0
    keychain_created=0
    keychain_dir=''
}

log="$(mktemp)"
cleanup() {
    local status=$?
    rm -f "$log"
    restore_keychains
    exit "$status"
}
trap cleanup EXIT
# A signal ends the script through exit, so the EXIT trap restores too.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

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
# boundary the README states for this OS. On macOS, in a throwaway keychain.
if [[ "$expected_os" = darwin ]]; then
    use_throwaway_keychain
fi
export BD_TEST_REAL_KEYCHAIN=1
run_tests "$real"
expect PASS "$real"
