//go:build !unix && !windows

package credhelper

func testPgrp() int { return 0 }

// processAlivePlatform has no process table to ask here: the pid is taken as
// gone.
func processAlivePlatform(int) bool { return false }
