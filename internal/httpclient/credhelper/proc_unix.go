//go:build unix

package credhelper

import (
	"os/exec"
	"syscall"
)

// processGroup puts a get or logout helper in a process group of its own,
// so a timeout or an interrupted bd kills the helper and everything it
// started, not only the helper.
type processGroup struct {
	cmd *exec.Cmd
}

func newProcessGroup(cmd *exec.Cmd) *processGroup {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return &processGroup{cmd: cmd}
}

// started is called once the helper runs. On unix the group exists from
// the fork (Setpgid), so there is nothing to do.
func (g *processGroup) started() {}

// kill kills the whole group (exec.Cmd.Cancel).
func (g *processGroup) kill() error {
	if g.cmd.Process == nil {
		return nil
	}
	// The group id is the helper's pid (Setpgid with Pgid 0).
	err := syscall.Kill(-g.cmd.Process.Pid, syscall.SIGKILL)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

// close releases what the group holds; on unix, nothing.
func (g *processGroup) close() {}
