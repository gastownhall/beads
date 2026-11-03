//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// hookWorkSysProcAttr starts a hook child as the leader of its own process
// group, so the deadline can stop the child together with the git and dolt
// processes it runs. A Dolt server the child auto-starts is not in that group:
// internal/doltserver detaches it (Setpgid) so it outlives the child.
func hookWorkSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// signalHookWorkGroup sends SIGTERM to the hook child's process group.
func signalHookWorkGroup(p *os.Process) error {
	err := syscall.Kill(-p.Pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// killHookWorkGroup sends SIGKILL to what is left of a finished hook child's
// process group: descendants that ignored SIGTERM, which WaitDelay's kill of
// the child alone leaves running. Call it only after Wait has returned. The
// group ID stays reserved while any member is alive, and an empty group
// answers ESRCH, which is the expected outcome and is ignored.
func killHookWorkGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
