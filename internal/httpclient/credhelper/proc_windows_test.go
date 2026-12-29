//go:build windows

package credhelper

import "syscall"

func testPgrp() int { return 0 }

// stillActive is STILL_ACTIVE, the exit code GetExitCodeProcess reports for
// a process that has not exited.
const stillActive = 259

// processQueryLimitedInformation is PROCESS_QUERY_LIMITED_INFORMATION.
const processQueryLimitedInformation = 0x1000

// processAlivePlatform reports whether pid is a process that has not exited.
func processAlivePlatform(pid int) bool {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h) //nolint:errcheck // a query handle; nothing to recover
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}
