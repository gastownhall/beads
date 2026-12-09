package embeddeddolt

import (
	"os"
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
