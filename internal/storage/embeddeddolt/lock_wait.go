package embeddeddolt

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// lockTimeoutEnv bounds how long an embedded open waits for Dolt's exclusive
// .dolt/noms/LOCK before failing (GH#8682). Before the bound, every embedded
// open retried the lock every <=5s until its context was cancelled — and no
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
// Unset, empty, malformed and negative values fall back to defaultLockWait.
func lockWaitFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv(lockTimeoutEnv))
	if raw == "" {
		return defaultLockWait
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return defaultLockWait
}
