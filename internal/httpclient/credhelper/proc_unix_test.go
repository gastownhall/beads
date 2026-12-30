//go:build unix

package credhelper

import (
	"errors"
	"syscall"
)

func testPgrp() int { return syscall.Getpgrp() }

// processAlivePlatform reports whether pid still exists (signal 0). A zombie
// counts as alive until its parent reaps it, which for an orphaned
// grandchild is init or launchd, promptly.
func processAlivePlatform(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
