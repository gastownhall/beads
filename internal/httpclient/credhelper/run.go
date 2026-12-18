package credhelper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// RequestEnv is the variable that carries the request to the helper.
const RequestEnv = "BEADS_CREDENTIAL_REQUEST"

// Run limits for get and logout. Variables so a test can shorten them.
var (
	runTimeout   = 30 * time.Second
	runWaitDelay = 5 * time.Second
)

// runResult is what one helper run produced.
type runResult struct {
	stdout []byte
	stderr string // sanitized, at most maxStderrKept bytes before sanitizing
	exit   error  // nil on exit 0
}

// errStdoutTooLarge reports stdout over maxStdoutBytes.
var errStdoutTooLarge = fmt.Errorf("the helper wrote more than %d bytes to stdout", maxStdoutBytes)

// capWriter keeps at most limit bytes and records an overflow; it never
// fails a write, so the helper is never blocked or killed by a full pipe.
type capWriter struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	room := w.limit - w.buf.Len()
	if room < len(p) {
		w.overflow = true
		if room > 0 {
			w.buf.Write(p[:room])
		}
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

// runHelper runs exe with argv [exe, action] and the request in env.
//
// get and logout: stdin is the null device, stderr is captured (first 4 KiB
// kept), the helper runs in its own process group (a Job Object on Windows)
// and that whole group is killed at runTimeout, when ctx ends, or when bd is
// interrupted (KillAll); then at most runWaitDelay more is spent waiting for
// the pipes.
//
// login: stdin and stderr are bd's own, there is no timeout, and the helper
// stays in bd's foreground process group so it can read the terminal and
// receives the user's Ctrl-C itself. A canceled login, or an interrupted bd,
// kills the helper; runWaitDelay bounds the wait for anything it left
// holding stdout.
func runHelper(ctx context.Context, exe, action string, env []string) runResult {
	interactive := action == ActionLogin
	parent := ctx
	if !interactive {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, runTimeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, exe, action) // #nosec G204 -- exe is the user's configured helper; argv is fixed
	cmd.Env = env
	stdout := &capWriter{limit: maxStdoutBytes}
	cmd.Stdout = stdout
	var stderr *capWriter
	var group *processGroup
	kill := func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
	if interactive {
		cmd.Stdin = os.Stdin
		cmd.Stderr = os.Stderr
	} else {
		// A nil Stdin is the null device.
		stderr = &capWriter{limit: maxStderrKept}
		cmd.Stderr = stderr
		group = newProcessGroup(cmd)
		kill = group.kill
		cmd.Cancel = group.kill
	}
	cmd.WaitDelay = runWaitDelay
	var err error
	if parent.Err() != nil {
		// Never start a helper for a caller that has already given up.
		err = parent.Err()
	} else {
		err = cmd.Start()
	}
	if err == nil && cmd.Process != nil {
		if group != nil {
			group.started()
		}
		id := register(kill)
		err = cmd.Wait()
		unregister(id)
		if group != nil {
			// Releases the job handle on Windows. A helper that exited on
			// its own is not killed after the fact: whatever it left running
			// is its business, as with any program bd runs.
			group.close()
		}
	}
	res := runResult{stdout: stdout.buf.Bytes(), exit: err}
	if errors.Is(err, exec.ErrWaitDelay) {
		// The helper exited 0; only something it left behind held a pipe.
		res.exit = nil
	}
	if res.exit != nil {
		switch {
		case parent.Err() != nil:
			// The caller's own deadline or cancellation, not bd's limit.
			res.exit = fmt.Errorf("the helper was stopped: %w", parent.Err())
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			res.exit = fmt.Errorf("the helper did not finish within %s and was killed", runTimeout)
		}
	}
	if stderr != nil {
		res.stderr = sanitizeStderr(stderr.buf.Bytes())
	}
	if stdout.overflow {
		res.exit = errStdoutTooLarge
		res.stdout = nil
	}
	return res
}

// live is every helper running now, with how to kill it: the process group
// of a get or logout, the process of a login.
var live = struct {
	mu   sync.Mutex
	next uint64
	m    map[uint64]func() error
	// killed is set by KillAll: bd is going down, so a helper that starts
	// after it (a race with the signal) is killed as soon as it registers.
	killed bool
}{m: map[uint64]func() error{}}

func register(kill func() error) uint64 {
	live.mu.Lock()
	live.next++
	id := live.next
	live.m[id] = kill
	killed := live.killed
	live.mu.Unlock()
	if killed {
		_ = kill()
	}
	return id
}

func unregister(id uint64) {
	live.mu.Lock()
	delete(live.m, id)
	live.mu.Unlock()
}

// KillAll kills every helper this process is running, the whole process
// group of a get or logout. bd's signal handler calls it on the first
// interrupt and again before a second interrupt exits, so no helper (or
// anything a helper started) outlives an interrupted bd.
func KillAll() {
	live.mu.Lock()
	live.killed = true
	kills := make([]func() error, 0, len(live.m))
	for _, k := range live.m {
		kills = append(kills, k)
	}
	live.mu.Unlock()
	for _, k := range kills {
		_ = k()
	}
}


// sanitizeStderr strips control characters (newlines become spaces) and
// format characters from captured stderr.
func sanitizeStderr(b []byte) string {
	s := strings.ToValidUTF8(string(b), "")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r == '\r' {
			return ' '
		}
		return r
	}, s)
	var out strings.Builder
	for _, r := range s {
		if isControlOrFormat(r) {
			continue
		}
		out.WriteRune(r)
	}
	return strings.TrimSpace(out.String())
}

var _ io.Writer = (*capWriter)(nil)
