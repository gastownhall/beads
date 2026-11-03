//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// hookWorkSysProcAttr leaves a hook child in bd's console process group:
// Windows has no POSIX process groups to signal.
func hookWorkSysProcAttr() *syscall.SysProcAttr {
	return nil
}

// signalHookWorkGroup kills the hook child. Windows has no SIGTERM, so the
// deadline stops the child at once rather than after hookWorkKillAfter.
func signalHookWorkGroup(p *os.Process) error {
	return p.Kill()
}

// killHookWorkGroup has nothing left to stop on Windows: the child was
// killed outright, and it has no process group of descendants to reach.
func killHookWorkGroup(*exec.Cmd) {}
