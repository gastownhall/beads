//go:build !unix && !windows

package credhelper

import "os/exec"

// processGroup on a platform with neither process groups nor job objects
// kills the helper alone.
type processGroup struct{ cmd *exec.Cmd }

func newProcessGroup(cmd *exec.Cmd) *processGroup { return &processGroup{cmd: cmd} }
func (g *processGroup) started()                  {}
func (g *processGroup) close()                    {}
func (g *processGroup) kill() error {
	if g.cmd.Process == nil {
		return nil
	}
	return g.cmd.Process.Kill()
}
