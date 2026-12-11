package embeddeddolt

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/remedy"
)

// lockWaitEnv names the environment variable that bounds how long an
// embedded open waits for the database lock (.dolt/noms/LOCK).
const lockWaitEnv = "BEADS_LOCK_TIMEOUT"

// defaultLockWait is how long an embedded open waits for the database lock
// when BEADS_LOCK_TIMEOUT is unset or unusable. Before GH#8682 the wait had
// no bound at all: a command that could not take the lock retried until it
// was killed.
const defaultLockWait = 60 * time.Second

// lockWaitFromEnv returns the bound on the embedded lock wait. It reads
// BEADS_LOCK_TIMEOUT on every call so tests can change it with t.Setenv.
//
// The grammar matches the other bd timeouts (timeoutFromEnv in
// internal/storage/dolt, BEADS_GATE_WAIT_TIMEOUT): a Go duration ("90s",
// "2m") or a bare number of seconds ("90"). Unset, empty, malformed and
// negative values give defaultLockWait. "0" means one attempt with no wait,
// as BEADS_GATE_WAIT_TIMEOUT=0 does. No value makes the wait unbounded.
func lockWaitFromEnv() time.Duration {
	return parseLockWait(os.Getenv(lockWaitEnv))
}

func parseLockWait(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultLockWait
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		d, err = time.ParseDuration(raw + "s")
	}
	if err != nil || d < 0 {
		return defaultLockWait
	}
	return d
}

// LockTimeoutError reports that an embedded open gave up waiting for the
// database lock (.dolt/noms/LOCK). Err is the driver's error, so
// errors.Is(err, nbs.ErrDatabaseLocked) still holds, and Error() starts with
// its text so callers that match "locked by another dolt process" keep
// matching.
type LockTimeoutError struct {
	// DataDir is the absolute embedded data directory the open targeted.
	DataDir string
	// LockPath is the absolute path of the LOCK file the open could not take.
	LockPath string
	// Waited is how long the open waited before giving up.
	Waited time.Duration
	// Limit is the effective BEADS_LOCK_TIMEOUT bound.
	Limit time.Duration
	// Canceled reports that the caller's context, not the bound, ended the
	// wait; errors.Is then also matches the context's error.
	Canceled bool
	// Pid is this process's pid: the waiter's, which is the holder's only
	// when this process holds the lock (SelfHandles).
	Pid int
	// SelfHandles counts the other OpenSQL handles this process held on
	// DataDir when the wait ended. Each handle locks every database under the
	// data directory, so a non-zero count means this process held the lock
	// when the wait ended. Whether it held it for the whole wait (other work
	// in this process, or a nested or leaked open) or took it during the
	// wait, after another holder, is SelfOldest against Waited (waitedOnSelf).
	SelfHandles int
	// SelfOldest is the age of the oldest of those handles.
	SelfOldest time.Duration
	// Err is the driver's lock error.
	Err error
	// ctxErr is the caller context's error when Canceled.
	ctxErr error
}

func (e *LockTimeoutError) Error() string {
	var b strings.Builder
	if e.Err != nil {
		b.WriteString(e.Err.Error())
	} else {
		b.WriteString("the database is locked by another dolt process")
	}
	b.WriteString("\n")
	lockPath := remedy.PrintedValue(e.LockPath)
	if e.Canceled {
		cause := "the command's context ended"
		if e.ctxErr != nil {
			cause += " (" + e.ctxErr.Error() + ")"
		}
		fmt.Fprintf(&b, "Stopped waiting for the database lock %s after %s: %s before the %s=%s bound.",
			lockPath, e.Waited.Round(time.Millisecond), cause, lockWaitEnv, e.Limit)
	} else {
		fmt.Fprintf(&b, "Gave up waiting for the database lock %s after %s (%s=%s).",
			lockPath, e.Waited.Round(time.Millisecond), lockWaitEnv, e.Limit)
	}
	b.WriteString("\n")
	b.WriteString(e.holderLine())
	return b.String()
}

// reportIssuesURL is where a self-wait that no other work explains is reported.
const reportIssuesURL = "https://github.com/gastownhall/beads/issues"

// Hint is the one-line remedy for a structured (--json) error. Like the
// message, it ends with the paste-ready host command when it offers one.
func (e *LockTimeoutError) Hint() string {
	if e.waitedOnSelf() {
		hint := "this process held the lock for the whole wait through another of its own handles: " +
			"if other work in this process was using the database, retry once it is done"
		if !e.Canceled {
			hint += " or set " + lockWaitEnv + " to wait longer"
		}
		return hint + "; if nothing else was, the open was likely nested or leaked, a bd bug: please report it at " + reportIssuesURL
	}
	var b strings.Builder
	holder := "the holder"
	if e.SelfHandles > 0 {
		b.WriteString("this process took the lock during the wait through another handle; ")
		holder = "any earlier holder"
	}
	if e.Canceled {
		b.WriteString("the command's context, not " + lockWaitEnv + ", ended the wait; ")
	} else {
		b.WriteString("set " + lockWaitEnv + " to wait longer, or ")
	}
	b.WriteString("find " + holder + " from the host with lslocks, or run: " + e.fuserCommand())
	return b.String()
}

// waitedOnSelf reports that this process held the lock for the whole wait:
// its oldest other handle on the data directory is at least as old as the
// wait. A handle the process took during the wait (a concurrent open that won
// the lock after another holder let it go) does not make the wait a self-wait.
// The handle's age proves the lock was this process's, not that the handle
// leaked: other work in the process, such as another goroutine's transaction,
// holds one the same way while it runs.
func (e *LockTimeoutError) waitedOnSelf() bool {
	return e.SelfHandles > 0 && e.SelfOldest >= e.Waited
}

// holderLine says who most likely holds the lock: this process, through
// another handle it held for the whole wait (other work in the process, or,
// when nothing else was running, likely a nested or leaked open); this
// process, through a handle it took during the wait after another holder; or
// another process. The last two end with the paste-ready host command that
// finds the holder: last on its line, with no period after it and no
// backticks around it, since bash and zsh run a pasted `...` as a command
// substitution, which a backtick in the quoted LOCK path would end, running
// the rest of the path (internal/remedy, #7868).
func (e *LockTimeoutError) holderLine() string {
	var b strings.Builder
	if e.waitedOnSelf() {
		fmt.Fprintf(&b, "This process (pid %d) held the lock for the whole wait through %d other open handle(s) on this data directory %s "+
			"(each handle locks every database in it), the oldest open for %s. "+
			"If other work in this process was using the database, retry once it is done",
			e.Pid, e.SelfHandles, remedy.PrintedValue(e.DataDir), e.SelfOldest.Round(time.Millisecond))
		// When the caller's context ended the wait, a larger bound cannot
		// help: the second line already names the context.
		if !e.Canceled {
			fmt.Fprintf(&b, " or set %s to wait longer", lockWaitEnv)
		}
		b.WriteString("; if nothing else was, the open was likely nested or leaked, a bd bug: please report it at " + reportIssuesURL + ".")
		return b.String()
	}
	holder := "the holder"
	if e.SelfHandles > 0 {
		fmt.Fprintf(&b, "This process (pid %d) took the lock during the wait through %d other open handle(s) on this data directory %s, "+
			"the oldest open for %s; before that another process may have held it (another bd command, a long push or maintenance run, "+
			"or a process in another container sharing this directory). ",
			e.Pid, e.SelfHandles, remedy.PrintedValue(e.DataDir), e.SelfOldest.Round(time.Millisecond))
		holder = "any earlier holder"
	} else {
		b.WriteString("Another process holds the lock (another bd command, a long push or maintenance run, " +
			"or a process in another container sharing this directory). ")
	}
	if !e.Canceled {
		fmt.Fprintf(&b, "Set %s to wait longer. ", lockWaitEnv)
	}
	b.WriteString("Find " + holder + " from the host with lslocks, or run: " + e.fuserCommand())
	return b.String()
}

// fuserCommand is the paste-ready host command that finds the LOCK's holder,
// for the end of a line and never between backticks (holderLine). The path
// goes in as one shell word, quoted for this platform's shells, or as a
// <LOCK> placeholder named escaped after the command when no quoting passes
// it on unchanged (internal/remedy).
func (e *LockTimeoutError) fuserCommand() string {
	arg, note := remedy.CommandArg(runtime.GOOS, e.LockPath, "<LOCK>")
	return "fuser -v " + arg + note
}

func (e *LockTimeoutError) Unwrap() []error {
	var errs []error
	if e.Err != nil {
		errs = append(errs, e.Err)
	}
	if e.Canceled && e.ctxErr != nil {
		errs = append(errs, e.ctxErr)
	}
	return errs
}

// failedToLoadDatabase extracts the database name from the engine's
// `failed to load database "<name>"` error, which names the database whose
// LOCK the open could not take (the engine loads every database under the
// data directory, not only the one the DSN selects).
var failedToLoadDatabase = regexp.MustCompile(`failed to load database "([^"]+)"`)

// lockPathFor returns the LOCK file an open of dataDir could not take, from
// the engine's error when it names a database, else from the database the
// open selected, else the data directory itself.
func lockPathFor(dataDir, database string, err error) string {
	if err != nil {
		if m := failedToLoadDatabase.FindStringSubmatch(err.Error()); m != nil {
			database = m[1]
		}
	}
	if strings.TrimSpace(database) == "" {
		return dataDir
	}
	return filepath.Join(dataDir, database, ".dolt", "noms", "LOCK")
}

// absDataDir is the key bd uses for a data directory: absolute and clean.
func absDataDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return filepath.Clean(dir)
}
