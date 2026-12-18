//go:build windows

package credhelper

import (
	"os/exec"
	"sync"

	"golang.org/x/sys/windows"
)

// processGroup is a Job Object holding a get or logout helper, so a timeout
// or an interrupted bd terminates the helper and every process it started.
type processGroup struct {
	cmd *exec.Cmd
	mu  sync.Mutex
	job windows.Handle
}

func newProcessGroup(cmd *exec.Cmd) *processGroup {
	return &processGroup{cmd: cmd}
}

// started creates the job and assigns the helper to it. A failure leaves
// the helper outside a job; kill then falls back to killing the helper.
func (g *processGroup) started() {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(g.cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	g.mu.Lock()
	g.job = job
	g.mu.Unlock()
}

// kill terminates the job, or the helper alone when it has no job.
func (g *processGroup) kill() error {
	g.mu.Lock()
	job := g.job
	g.mu.Unlock()
	if job != 0 {
		return windows.TerminateJobObject(job, 1)
	}
	if g.cmd.Process != nil {
		return g.cmd.Process.Kill()
	}
	return nil
}

// close releases the job handle. The job has no kill-on-close limit: as on
// unix, the group is killed on a timeout or an interrupted bd only, never
// after a helper that finished normally.
func (g *processGroup) close() {
	g.mu.Lock()
	job := g.job
	g.job = 0
	g.mu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}
