//go:build unix

package main

import (
	"os"
	"syscall"
)

// processGroup is this process's group id.
func processGroup() int { return syscall.Getpgrp() }

// stdinTarget is what fd 0 refers to, where the platform says (Linux).
func stdinTarget() string {
	t, err := os.Readlink("/proc/self/fd/0")
	if err != nil {
		return ""
	}
	return t
}
