package credhelper

import (
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"
)

// savedTerminals holds the restore of every terminal state a running login
// saved, so RestoreTerminals can put them back on a path that never returns
// to runHelper (bd's second interrupt exits the process).
var savedTerminals = struct {
	mu   sync.Mutex
	next uint64
	m    map[uint64]func()
}{m: map[uint64]func(){}}

// saveTerminal records the terminal state of f (bd's stdin) and returns the
// function that puts it back, or nil when f is not a terminal. A login
// helper may turn echo off for a passphrase; if it is killed before it
// restores the terminal, bd does. Until the returned function runs, the
// state is also restored by RestoreTerminals.
func saveTerminal(f *os.File) func() {
	fd := int(f.Fd()) // #nosec G115 -- a file descriptor fits in an int
	if !term.IsTerminal(fd) {
		return nil
	}
	st, err := term.GetState(fd)
	if err != nil {
		return nil
	}
	var once sync.Once
	restore := func() { once.Do(func() { _ = term.Restore(fd, st) }) }
	savedTerminals.mu.Lock()
	savedTerminals.next++
	id := savedTerminals.next
	savedTerminals.m[id] = restore
	savedTerminals.mu.Unlock()
	return func() {
		savedTerminals.mu.Lock()
		delete(savedTerminals.m, id)
		savedTerminals.mu.Unlock()
		restore()
	}
}

// RestoreTerminals puts back the terminal state saved before every login
// helper still running. bd's signal handler calls it, after KillAll, before
// a second interrupt exits the process, since that exit skips the deferred
// restore in runHelper.
func RestoreTerminals() {
	savedTerminals.mu.Lock()
	restores := make([]func(), 0, len(savedTerminals.m))
	for _, r := range savedTerminals.m {
		restores = append(restores, r)
	}
	savedTerminals.mu.Unlock()
	for _, r := range restores {
		r()
	}
}

// loginStop stops a login helper: the first request sends os.Interrupt (as
// the user's Ctrl-C would) and kills it after grace if it is still
// running; KillAll after that first request kills it at once.
type loginStop struct {
	cmd         *exec.Cmd
	grace       time.Duration
	interrupted atomic.Bool
}

// interrupt asks the helper to stop, once (exec.Cmd.Cancel).
func (s *loginStop) interrupt() error {
	if !s.interrupted.CompareAndSwap(false, true) {
		return nil
	}
	return stopProcess(s.cmd, s.grace)
}

// killAll is KillAll's kill: an interrupt the first time, SIGKILL once the
// helper has already been asked.
func (s *loginStop) killAll() error {
	if s.interrupted.CompareAndSwap(false, true) {
		return stopProcess(s.cmd, s.grace)
	}
	if p := s.cmd.Process; p != nil {
		return p.Kill()
	}
	return nil
}

// stopProcess sends os.Interrupt to a login helper and kills it if it is
// still running after grace. Where os.Interrupt cannot be sent (Windows),
// it kills at once.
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
