//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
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
// kill of the child alone leaves running. An empty group answers ESRCH, the
// usual outcome, which is ignored.
//
// The group ID stays reserved only while a member is alive. Once the last one
// exits, the kernel may give the ID to a new process, and if that process
// leads a group of its own before this call (the time between reaping the
// child and this call), the SIGKILL reaches that unrelated group. That needs
// the PID space to wrap within that window; it is accepted, not ruled out.
func killHookWorkGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// watchHookWorkQuit calls stop when bd receives SIGQUIT (Ctrl-\) while a hook
// child runs. bd does not handle SIGQUIT: the Go runtime prints the goroutine
// stacks and exits. The child is outside the terminal's foreground process
// group, so the terminal's SIGQUIT does not reach it, and it would be left
// running with nothing to enforce its budget.
//
// The returned function ends the watch; call it once the child is stopped and
// reaped. If SIGQUIT arrived, it does not return: it hands the signal back to
// the runtime, which ends bd the way it ends on any SIGQUIT.
func watchHookWorkQuit(stop func()) (end func()) {
	quit := make(chan os.Signal, 1)
	done := make(chan struct{})
	watched := make(chan bool)
	signal.Notify(quit, syscall.SIGQUIT)
	go func() {
		select {
		case <-quit:
			stop()
			watched <- true
		case <-done:
			watched <- false
		}
	}()
	return func() {
		signal.Stop(quit)
		close(done)
		arrived := <-watched
		select {
		case <-quit: // it arrived as the watch ended
			arrived = true
		default:
		}
		if !arrived {
			return
		}
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGQUIT)
		// The runtime ends the process on that signal. Should it ever not,
		// exit with the status a shell reports for SIGQUIT.
		<-time.After(hookWorkKillAfter)
		os.Exit(128 + int(syscall.SIGQUIT))
	}
}
