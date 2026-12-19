//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// hookWorkSysProcAttr leaves a hook child in bd's console process group:
// Windows has no POSIX process groups to signal, and the console delivers a
// Ctrl-C or Ctrl-Break to the child as well as to bd.
func hookWorkSysProcAttr() *syscall.SysProcAttr {
	return nil
}

// signalHookWorkGroup kills the hook child. Windows has no SIGTERM, so a
// stop ends the child at once rather than hookWorkKillAfter later, and the
// processes the child started are not reached.
func signalHookWorkGroup(p *os.Process) error {
	return p.Kill()
}

// killHookWorkGroup has nothing left to stop on Windows: the child was
// killed outright, and it has no process group of descendants to reach.
func killHookWorkGroup(*exec.Cmd) {}

// watchHookWorkQuit has nothing to watch on Windows: there is no SIGQUIT, and
// the child shares bd's console, so no console signal reaches bd alone.
func watchHookWorkQuit(func()) (end func()) {
	return func() {}
}
