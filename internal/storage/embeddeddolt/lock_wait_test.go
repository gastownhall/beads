package embeddeddolt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLockWaitFromEnv pins the BEADS_LOCK_TIMEOUT grammar (AC-5), shared
// with BEADS_GATE_WAIT_TIMEOUT: a Go duration ("90s", "2m") or bare seconds
// ("90"); unset, empty, malformed and negative values fall back to the 60s
// default; "0" asks for one attempt with no wait.
func TestLockWaitFromEnv(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{"unset", "", defaultLockWait},
		{"blank", "   ", defaultLockWait},
		{"malformed word", "abc", defaultLockWait},
		{"malformed unit", "1x", defaultLockWait},
		{"negative bare seconds", "-5", defaultLockWait},
		{"negative duration", "-5s", defaultLockWait},
		{"bare seconds", "90", 90 * time.Second},
		{"duration seconds", "90s", 90 * time.Second},
		{"duration minutes", "2m", 2 * time.Minute},
		{"zero", "0", 0},
		{"zero with unit", "0s", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(lockTimeoutEnv, tc.raw)
			if got := lockWaitFromEnv(); got != tc.want {
				t.Fatalf("BEADS_LOCK_TIMEOUT=%q = %s; want %s", tc.raw, got, tc.want)
			}
		})
	}
}

// TestLockTimeoutErrorMessage builds LockTimeoutError values by hand and
// pins every branch of the message: the driver text stays verbatim, the
// wait line names the lock path and the knob with its effective limit, the
// self-holder line names the pid and the oldest handle's age, and the
// other-process line names the host tools that find a cross-container
// holder. Unwrap exposes both the driver error and, when canceled, the
// context error.
func TestLockTimeoutErrorMessage(t *testing.T) {
	errLocked := errors.New("failed to load database \"beads\": the database is locked by another dolt process")
	base := LockTimeoutError{
		DataDir:  "/ws/.beads/embeddeddolt",
		LockPath: "/ws/.beads/embeddeddolt/beads/.dolt/noms/LOCK",
		Waited:   2 * time.Second,
		Limit:    2 * time.Second,
		Err:      errLocked,
	}

	other := base
	msg := other.Error()
	for _, want := range []string{
		errLocked.Error(), // driver text verbatim
		other.LockPath,
		"2s", // waited and the effective limit
		lockTimeoutEnv,
		"lslocks", "fuser", // host tools find a cross-container holder
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("other-process message missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "pid") {
		t.Errorf("other-process message must not blame this process:\n%s", msg)
	}

	self := base
	self.SelfHandles = 2
	self.SelfOldest = 90 * time.Second
	msg = self.Error()
	for _, want := range []string{
		errLocked.Error(),
		self.LockPath,
		lockTimeoutEnv,
		strconv.Itoa(os.Getpid()),
		"2 other open handle(s)",
		"oldest open for 1m30s",
		"please report it",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("self-holder message missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "lslocks") {
		t.Errorf("self-holder message must not point at other processes:\n%s", msg)
	}

	canceled := base
	canceled.Canceled = true
	canceled.cancelErr = context.DeadlineExceeded
	canceled.Err = fmt.Errorf("open: %w", errLocked)
	if !errors.Is(&canceled, errLocked) {
		t.Errorf("errors.Is(LockTimeoutError, driver sentinel) = false; want true via Unwrap")
	}
	if !errors.Is(&canceled, context.DeadlineExceeded) {
		t.Errorf("errors.Is(LockTimeoutError, context.DeadlineExceeded) = false; want true via Unwrap")
	}
	msg = canceled.Error()
	if !strings.Contains(msg, "deadline or cancellation") {
		t.Errorf("canceled message must say the deadline ended the wait:\n%s", msg)
	}
}
