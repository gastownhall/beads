#!/usr/bin/env bash
# Repro for bd-vy5gvo (gastownhall/beads#6076): on Windows, dolt/git children of
# the console-less db-proxy-child must not allocate a console. Linux cannot run
# the Windows spawn path, so assert the creation flags statically.
set -u
fail=0

# 1. internal/doltserver procAttrDetached (long-lived dolt sql-server) must
#    suppress console allocation, not only set CREATE_NEW_PROCESS_GROUP.
body=$(awk '/^func procAttrDetached\(\)/,/^}/' internal/doltserver/doltserver_windows.go)
if ! grep -Eq 'DETACHED_PROCESS|CREATE_NO_WINDOW' <<<"$body"; then
  echo "FAIL: internal/doltserver/doltserver_windows.go procAttrDetached sets no DETACHED_PROCESS/CREATE_NO_WINDOW:"
  echo "$body"
  fail=1
fi

# 2. internal/storage/dbproxy/server spawns dolt init/config/sql-server and git
#    config from a DETACHED_PROCESS parent; none of them may run with a nil
#    SysProcAttr on Windows.
srcs=$(ls internal/storage/dbproxy/server/*.go | grep -v '_test\.go$')
if ! grep -q 'SysProcAttr' $srcs; then
  echo "FAIL: internal/storage/dbproxy/server never sets SysProcAttr on its dolt/git spawns:"
  grep -n 'exec.CommandContext' internal/storage/dbproxy/server/doltserver.go
  fail=1
fi
if ! grep -rqE 'CREATE_NO_WINDOW|DETACHED_PROCESS' internal/storage/dbproxy/server; then
  echo "FAIL: no Windows file in internal/storage/dbproxy/server applies CREATE_NO_WINDOW or DETACHED_PROCESS"
  fail=1
fi

[ "$fail" -eq 0 ] && echo "PASS: Windows dolt/git spawns suppress console allocation"
exit "$fail"
