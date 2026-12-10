package embeddeddolt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestLockWaitFromEnv pins the BEADS_LOCK_TIMEOUT grammar (GH#8682): a Go
// duration or bare seconds; unset, empty, malformed and negative values fall
// back to the 60 s default; 0 means no wait. No value is unbounded.
func TestLockWaitFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		set  bool
		want time.Duration
	}{
		{set: false, want: 60 * time.Second},
		{raw: "", set: true, want: 60 * time.Second},
		{raw: "   ", set: true, want: 60 * time.Second},
		{raw: "abc", set: true, want: 60 * time.Second},
		{raw: "1x", set: true, want: 60 * time.Second},
		{raw: "-5", set: true, want: 60 * time.Second},
		{raw: "-5s", set: true, want: 60 * time.Second},
		{raw: "90", set: true, want: 90 * time.Second},
		{raw: "90s", set: true, want: 90 * time.Second},
		{raw: " 90s ", set: true, want: 90 * time.Second},
		{raw: "2m", set: true, want: 2 * time.Minute},
		{raw: "0", set: true, want: 0},
		{raw: "0s", set: true, want: 0},
	}
	for _, tc := range cases {
		name := tc.raw
		if !tc.set {
			name = "unset"
		}
		t.Run(name, func(t *testing.T) {
			if tc.set {
				t.Setenv(lockWaitEnv, tc.raw)
			} else {
				t.Setenv(lockWaitEnv, "")
			}
			if got := lockWaitFromEnv(); got != tc.want {
				t.Errorf("%s=%q: got %s, want %s", lockWaitEnv, tc.raw, got, tc.want)
			}
		})
	}
}

// TestLockTimeoutErrorMessage pins LockTimeoutError's message and Unwrap
// without cgo or an engine (GH#8682): the driver text stays verbatim, the
// message names the LOCK path, the wait and the BEADS_LOCK_TIMEOUT limit; the
// self-holder line names this pid and the oldest handle's age, while the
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
		Pid:      4242,
		Err:      errLocked,
	}

	other := base
	msg := other.Error()
	for _, want := range []string{
		errLocked.Error(), // driver text verbatim
		other.LockPath,
		"2s", // waited and the effective limit
		lockWaitEnv,
		"lslocks", "fuser", // host tools find a cross-container holder
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("other-process message missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "pid") {
		t.Errorf("other-process message must not blame this process:\n%s", msg)
	}
	if strings.HasSuffix(msg, "\n") {
		t.Errorf("message must not end in a newline:\n%q", msg)
	}

	self := base
	self.SelfHandles = 2
	self.SelfOldest = 90 * time.Second
	msg = self.Error()
	for _, want := range []string{
		errLocked.Error(),
		self.LockPath,
		lockWaitEnv,
		fmt.Sprintf("pid %d", self.Pid),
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
	canceled.ctxErr = context.DeadlineExceeded
	canceled.Err = fmt.Errorf("open: %w", errLocked)
	if !errors.Is(&canceled, errLocked) {
		t.Errorf("errors.Is(LockTimeoutError, driver sentinel) = false; want true via Unwrap")
	}
	if !errors.Is(&canceled, context.DeadlineExceeded) {
		t.Errorf("errors.Is(LockTimeoutError, context.DeadlineExceeded) = false; want true via Unwrap")
	}
	msg = canceled.Error()
	for _, want := range []string{"Stopped waiting", "context ended", lockWaitEnv} {
		if !strings.Contains(msg, want) {
			t.Errorf("canceled message missing %q:\n%s", want, msg)
		}
	}
	if errors.Is(&other, context.DeadlineExceeded) {
		t.Errorf("errors.Is(non-canceled LockTimeoutError, context.DeadlineExceeded) = true; want false")
	}
}
