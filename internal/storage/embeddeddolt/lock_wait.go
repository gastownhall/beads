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
func lockWaitFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv(lockWaitEnv))
	if raw == "" {
		return defaultLockWait
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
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
	// Err is the driver's lock error.
	Err error
}

func (e *LockTimeoutError) Error() string {
	var b strings.Builder
	if e.Err != nil {
		b.WriteString(e.Err.Error())
	} else {
		b.WriteString("the database is locked by another dolt process")
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "Gave up waiting for the database lock %s after %s (%s=%s).",
		e.LockPath, e.Waited.Round(time.Millisecond), lockWaitEnv, e.Limit)
	return b.String()
}

func (e *LockTimeoutError) Unwrap() []error {
	if e.Err == nil {
		return nil
	}
	return []error{e.Err}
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
