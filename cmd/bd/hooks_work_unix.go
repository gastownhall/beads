//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// hookWorkSysProcAttr starts a hook child as the leader of its own process
// group, so that stopping it reaches the git and dolt processes it runs. A
// Dolt server the child auto-starts is not in that group:
// internal/doltserver detaches it (Setpgid) so it outlives the child.
func hookWorkSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// signalHookWorkGroup asks the hook child and the processes it started to
// stop: SIGTERM to its process group.
func signalHookWorkGroup(p *os.Process) error {
	err := syscall.Kill(-p.Pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// killHookWorkGroup sends SIGKILL to what is left of a reaped hook child's
// process group: the processes it started that ignored SIGTERM, which the
// kill of the child alone leaves running. The group ID stays reserved while
// any member is alive, and an empty group answers ESRCH, which is the expected
// outcome and is ignored.
func killHookWorkGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
