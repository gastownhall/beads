package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Hook work is the child processes beads itself starts from a git hook:
// `bd export` in pre-commit, `bd import` in post-merge and post-checkout.
// They open the store (embedded lock, server dial or start), so they are the
// hook work that can stall, and a stalled store must not hold a commit, merge
// or checkout (GH#2453). Everything about running such a child is in this
// file and its two platform halves: the budget, the process group, the
// signals that stop it, and what counts as success. The hook lanes build a
// hookWork and call run.
//
// The budget does not cover the chained <hook>.old (runChainedHook). That is
// the user's own gate: bounding it let a slow linter's commit through as
// though it had passed (GH#2732), and the 124/142 statuses a shell-side
// timeout helper reported it with were also statuses bd or the gate itself
// can exit with (GH#7087). The deadline is not in the generated shell either:
// each host's timeout helper behaved differently (GH#5503, GH#5541, GH#7753),
// and exec.CommandContext behaves the same everywhere.

// hookWorkTimeoutDefault is the budget of one hook child.
const hookWorkTimeoutDefault = 300 * time.Second

// hookWorkTimeoutEnv overrides hookWorkTimeoutDefault, in positive whole
// seconds.
const hookWorkTimeoutEnv = "BEADS_HOOK_TIMEOUT"

// hookWorkKillAfter is how long a hook child gets to exit after it was asked
// to stop, before it is killed. bd catches its first SIGTERM to flush a
// pending batch commit (setupGracefulShutdown), so it needs a moment.
const hookWorkKillAfter = 2 * time.Second

// hookWorkTimeout resolves the budget of one hook child. An unset or empty
// BEADS_HOOK_TIMEOUT gives the default. Anything other than positive whole
// seconds warns and gives the default.
func hookWorkTimeout() time.Duration {
	raw := os.Getenv(hookWorkTimeoutEnv)
	if raw == "" {
		return hookWorkTimeoutDefault
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seconds <= 0 || strings.Trim(raw, "0123456789") != "" ||
		seconds > int64(math.MaxInt64/time.Second) {
		fmt.Fprintf(os.Stderr, "beads: invalid %s; using %d seconds\n", hookWorkTimeoutEnv, int64(hookWorkTimeoutDefault/time.Second))
		return hookWorkTimeoutDefault
	}
	return time.Duration(seconds) * time.Second
}

// hookWorkTimeoutError is what run returns for a child that was stopped
// because its budget ran out. It is a context.DeadlineExceeded.
type hookWorkTimeoutError struct {
	budget time.Duration
}

func (e hookWorkTimeoutError) Error() string {
	return fmt.Sprintf("did not finish within %ds and was stopped (raise %s to wait longer)",
		int64(e.budget/time.Second), hookWorkTimeoutEnv)
}

func (hookWorkTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// hookWork is one child process of a git hook.
type hookWork struct {
	path string   // the executable
	args []string // its arguments
	dir  string   // its working directory
	env  []string // its environment
	// stderr receives the child's standard error as it is written. When nil,
	// standard error is returned by run together with standard output.
	stderr io.Writer
}

// bdHookWork is the hook child `bd <args>`, started the way every hook lane
// starts its bd: from the project root (exportSubprocessDir) and with the hook
// marker kept in its environment (hookSubprocessEnv).
func bdHookWork(beadsDir string, args ...string) hookWork {
	return hookWork{
		path: "bd",
		args: args,
		dir:  exportSubprocessDir(beadsDir),
		env:  hookSubprocessEnv(os.Environ()),
	}
}

// run runs the child under the work budget and returns what it printed. A nil
// error means the child exited 0. Any other outcome is one failure for the
// caller to warn about and continue past: the child failed, could not start,
// or was stopped, in which case nothing of it is left running.
//
// The child is stopped when the budget runs out, when bd is told to shut down
// (the root context: SIGINT, SIGTERM, SIGHUP), and on SIGQUIT. It runs
// outside the terminal's foreground process group (hookWorkSysProcAttr), so
// none of those reach it unless bd passes them on. Stopping is the same in
// each case: the child and the processes it started are asked to stop
// (signalHookWorkGroup), the child is killed hookWorkKillAfter later, and
// whatever is left of its group is killed once it is reaped. A Dolt server
// the child auto-started is outside the group and keeps running.
func (w hookWork) run() ([]byte, error) {
	budget := hookWorkTimeout()
	ctx, cancel := context.WithTimeout(getRootContext(), budget)
	defer cancel()

	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, w.path, w.args...) // #nosec G204 -- the hook lanes pass bd and fixed arguments
	cmd.Dir = w.dir
	cmd.Env = w.env
	cmd.Stdout = &out
	cmd.Stderr = &out
	if w.stderr != nil {
		cmd.Stderr = w.stderr
	}
	cmd.SysProcAttr = hookWorkSysProcAttr()
	cmd.Cancel = func() error { return signalHookWorkGroup(cmd.Process) }
	cmd.WaitDelay = hookWorkKillAfter

	err := cmd.Start()
	if err == nil {
		endQuitWatch := watchHookWorkQuit(cancel)
		err = cmd.Wait()
		if ctx.Err() != nil {
			killHookWorkGroup(cmd)
		}
		endQuitWatch()
	}

	switch {
	case err == nil:
		return out.Bytes(), nil
	case cmd.ProcessState != nil && cmd.ProcessState.Success():
		// The child exited 0, and Wait still reports an error: the child
		// finished its work on the stop request (Wait then returns the
		// context's error), or a process it started held its output open
		// past hookWorkKillAfter (exec.ErrWaitDelay).
		return out.Bytes(), nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return out.Bytes(), hookWorkTimeoutError{budget: budget}
	default:
		return out.Bytes(), err
	}
}
