package credhelper

import (
	"os"
	"os/exec"
	"time"

	"golang.org/x/term"
)

// saveTerminal records the terminal state of f (bd's stdin) and returns the
// function that puts it back, or nil when f is not a terminal. A login
// helper may turn echo off for a passphrase; if it is killed before it
// restores the terminal, bd does.
func saveTerminal(f *os.File) func() {
	fd := int(f.Fd()) // #nosec G115 -- a file descriptor fits in an int
	if !term.IsTerminal(fd) {
		return nil
	}
	st, err := term.GetState(fd)
	if err != nil {
		return nil
	}
	return func() { _ = term.Restore(fd, st) }
}

// stopProcess asks a login helper to stop (os.Interrupt, as the user's
// Ctrl-C would) and kills it if it is still running after grace. Where
// os.Interrupt cannot be sent (Windows), it kills at once.
func stopProcess(cmd *exec.Cmd, grace time.Duration) error {
	p := cmd.Process
	if p == nil {
		return nil
	}
	if err := p.Signal(os.Interrupt); err != nil {
		return p.Kill()
	}
	time.AfterFunc(grace, func() {
		// A helper that already exited (and was waited for) makes Kill
		// return os.ErrProcessDone; nothing else is signaled.
		_ = p.Kill()
	})
	return nil
}
