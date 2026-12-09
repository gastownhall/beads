package embeddeddolt

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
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
	// Pid is this process's pid.
	Pid int
	// SelfHandles counts the other OpenSQL handles this process held on
	// DataDir when the wait ended. Each handle locks every database under the
	// data directory, so a non-zero count means the process was (at least
	// possibly) waiting on itself: a nested or leaked open.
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
	if e.Canceled {
		cause := "the command's context ended"
		if e.ctxErr != nil {
			cause += " (" + e.ctxErr.Error() + ")"
		}
		fmt.Fprintf(&b, "Stopped waiting for the database lock %s after %s: %s before the %s=%s bound.",
			e.LockPath, e.Waited.Round(time.Millisecond), cause, lockWaitEnv, e.Limit)
	} else {
		fmt.Fprintf(&b, "Gave up waiting for the database lock %s after %s (%s=%s).",
			e.LockPath, e.Waited.Round(time.Millisecond), lockWaitEnv, e.Limit)
	}
	b.WriteString("\n")
	b.WriteString(e.holderLine())
	return b.String()
}

// Hint is the one-line remedy for a structured (--json) error.
func (e *LockTimeoutError) Hint() string {
	if e.SelfHandles > 0 {
		return "this process waited on its own open handle: a bd bug, please report it at https://github.com/gastownhall/beads/issues"
	}
	return fmt.Sprintf("find the holder from the host with `lslocks` or `fuser -v %s`, or set %s to wait longer", e.LockPath, lockWaitEnv)
}

// holderLine says who most likely holds the lock: this process, through
// another handle it opened, or another process.
func (e *LockTimeoutError) holderLine() string {
	if e.SelfHandles > 0 {
		return fmt.Sprintf("This process (pid %d) already holds %d other open handle(s) on this data directory %s "+
			"(each handle locks every database in it), the oldest open for %s: "+
			"a nested or leaked open, a bd bug: please report it at https://github.com/gastownhall/beads/issues.",
			e.Pid, e.SelfHandles, e.DataDir, e.SelfOldest.Round(time.Millisecond))
	}
	return fmt.Sprintf("Another process holds the lock (another bd command, a long push or maintenance run, "+
		"or a process in another container sharing this directory). "+
		"Find it from the host with `lslocks` or `fuser -v %s`. Set %s to wait longer.",
		e.LockPath, lockWaitEnv)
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
