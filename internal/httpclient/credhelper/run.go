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
// and that whole group is killed at runTimeout or when ctx ends; then at most
// runWaitDelay more is spent waiting for the pipes.
//
// login: stdin and stderr are bd's own, there is no timeout, and the helper
// stays in bd's foreground process group so it can read the terminal and
// receives the user's Ctrl-C itself.
func runHelper(ctx context.Context, exe, action string, env []string) runResult {
	interactive := action == ActionLogin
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
	if interactive {
		cmd.Stdin = os.Stdin
		cmd.Stderr = os.Stderr
	} else {
		// A nil Stdin is the null device.
		stderr = &capWriter{limit: maxStderrKept}
		cmd.Stderr = stderr
		group = newProcessGroup(cmd)
		cmd.Cancel = group.kill
		cmd.WaitDelay = runWaitDelay
	}
	err := cmd.Start()
	if err == nil {
		if group != nil {
			group.started()
		}
		err = cmd.Wait()
		if group != nil {
			// A grandchild left behind is never left running behind bd.
			group.close()
		}
	}
	res := runResult{stdout: stdout.buf.Bytes(), exit: err}
	if errors.Is(err, exec.ErrWaitDelay) {
		// The helper exited 0; only something it left behind held a pipe.
		res.exit = nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil && res.exit != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			res.exit = fmt.Errorf("the helper did not finish within %s and was killed", runTimeout)
		} else {
			res.exit = fmt.Errorf("the helper was stopped: %w", ctxErr)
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
