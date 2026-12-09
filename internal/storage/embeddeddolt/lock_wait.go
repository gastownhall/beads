package embeddeddolt

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// lockTimeoutEnv bounds how long an embedded open waits for Dolt's exclusive
// .dolt/noms/LOCK before failing (GH#8682). Before the bound, every embedded
// open retried the lock every <=5s until its context was canceled — and no
// bd command context has a deadline, which is how a read-only show waited
// 5h42m on a wedged holder.
const lockTimeoutEnv = "BEADS_LOCK_TIMEOUT"

// defaultLockWait is the bound when BEADS_LOCK_TIMEOUT is unset, empty or
// unparsable: long enough to ride out ordinary contention (a concurrent
// command's open, a short push), short enough that a wedged holder fails
// visibly instead of hanging for hours.
const defaultLockWait = 60 * time.Second

// lockWaitFromEnv resolves the embedded lock-wait bound from BEADS_LOCK_TIMEOUT
// on every open, so t.Setenv takes effect. The grammar matches
// BEADS_GATE_WAIT_TIMEOUT: a Go duration ("90s", "2m") or bare seconds ("90").
// Unset, empty, malformed and negative values fall back to defaultLockWait;
// "0" asks for one attempt with no wait, for scripts that want the old
// fail-fast behavior. No value makes the wait unbounded.
func lockWaitFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv(lockTimeoutEnv))
	if raw == "" {
		return defaultLockWait
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d > 0 {
			return d
		}
		if d == 0 {
			return 0
		}
		return defaultLockWait
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return defaultLockWait
}

// LockTimeoutError reports that an embedded open gave up waiting for Dolt's
// exclusive .dolt/noms/LOCK. It names the lock, the time waited and the knob
// that bounds the wait, and says whether this same process already holds
// another handle on the data directory — a nested or leaked open that is
// waiting on itself, which the process cannot out-wait.
//
// Error()'s first line is the driver's text verbatim, so the existing string
// classifiers (isLockError, isEmbeddedLockOutput, the recovery docs) keep
// matching.
type LockTimeoutError struct {
	// DataDir is the absolute embedded data directory whose databases are
	// locked; every handle locks every database under it, whatever its
	// database argument.
	DataDir string
	// LockPath is the absolute path of the LOCK file the waiter names.
	LockPath string
	// Waited is how long the open retried before giving up.
	Waited time.Duration
	// Limit is the effective BEADS_LOCK_TIMEOUT bound for this open.
	Limit time.Duration
	// Canceled reports that the caller's context was done when the wait
	// ended (the deadline or cancellation won, not the bound).
	Canceled bool
	// SelfHandles is how many other live OpenSQL handles this process held
	// on DataDir while this one waited.
	SelfHandles int
	// SelfOldest is the age of the oldest of those handles.
	SelfOldest time.Duration
	// Err is the driver's error; it wraps nbs.ErrDatabaseLocked.
	Err error

	// cancelErr is ctx.Err() captured when the wait ended, so Unwrap can
	// expose it (errors.Is(err, context.DeadlineExceeded)) without this
	// file depending on how it was captured.
	cancelErr error
}

// Error builds the message: the driver's text, the wait line (lock path,
// waited, effective bound and knob), then either the self-handle line or the
// other-process line.
func (e *LockTimeoutError) Error() string {
	var b strings.Builder
	b.WriteString(e.Err.Error())
	if e.Canceled {
		fmt.Fprintf(&b, "\nGave up after %s waiting for the embedded database lock at %s — the command's own deadline or cancellation ended the wait, before the %s limit of %s.\n",
			e.Waited.Round(time.Second), e.LockPath, lockTimeoutEnv, e.Limit)
	} else {
		fmt.Fprintf(&b, "\nWaited %s for the embedded database lock at %s, giving up after %s (set %s to wait longer, or 0 to fail fast).\n",
			e.Waited.Round(time.Second), e.LockPath, e.Limit, lockTimeoutEnv)
	}
	if e.SelfHandles > 0 {
		fmt.Fprintf(&b, "This process (pid %d) already holds %d other open handle(s) on this data directory (%s) — each handle locks every database in it — the oldest open for %s: a nested or leaked open, a bd bug: please report it.\n",
			os.Getpid(), e.SelfHandles, e.DataDir, e.SelfOldest.Round(time.Second))
	} else {
		fmt.Fprintf(&b, "Another process holds the lock (another bd command, a long push or maintenance run, or a process in another container sharing this directory). Find it from the host with `lslocks` or `fuser -v %s`. Set %s to wait longer.\n",
			e.LockPath, lockTimeoutEnv)
	}
	return b.String()
}

// Unwrap exposes the driver's error (so errors.Is(err, nbs.ErrDatabaseLocked)
// holds) and, when the caller's context ended the wait, that context error
// (so errors.Is(err, context.DeadlineExceeded) holds for a deadline).
func (e *LockTimeoutError) Unwrap() []error {
	errs := make([]error, 0, 2)
	if e.Err != nil {
		errs = append(errs, e.Err)
	}
	if e.cancelErr != nil {
		errs = append(errs, e.cancelErr)
	}
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// lockPathFor names the LOCK file of database under dataDir. Every open
// handle locks every database under the data dir; database selects the one
// this open came for. An empty database (initSchema, clone) still gets a
// path — the data dir's own — which names the directory the locks live in.
func lockPathFor(dataDir, database string) string {
	return filepath.Join(dataDir, database, ".dolt", "noms", "LOCK")
}
