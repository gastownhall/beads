//go:build unix

package credhelper

import "syscall"

func testPgrp() int { return syscall.Getpgrp() }
