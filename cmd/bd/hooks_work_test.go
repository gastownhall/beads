package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// The tests of hookWork.run start this test binary as the child, so they run
// on every platform bd is tested on, Windows included. The hook lane tests in
// hooks_work_timeout_test.go use POSIX shell stand-ins for bd and skip there.
//
// TestMain hands such a child to dispatchHookWorkHelper before testMainInner.
// testMainInner builds a suite temp root and an isolated HOME and, in cgo
// builds, brings up the shared Dolt test server: seconds of start-up a helper
// does not need and that ate the budget of the stalled-child case on a loaded
// host. A helper also ends with os.Exit, which would skip that cleanup.

const (
	// hookWorkHelperEnv tells dispatchHookWorkHelper what to do.
	hookWorkHelperEnv = "BD_TEST_HOOK_WORK_HELPER"
	// hookWorkHelperStartedEnv names the file the helper writes its PID to
	// once it runs, so a test can prove the child ran and find it.
	hookWorkHelperStartedEnv = "BD_TEST_HOOK_WORK_HELPER_STARTED"
	// hookWorkHelperChildStartedEnv is hookWorkHelperStartedEnv for the child
	// of a helper that runs hook work itself.
	hookWorkHelperChildStartedEnv = "BD_TEST_HOOK_WORK_HELPER_CHILD_STARTED"
)

// hookWorkHelperArgs are the arguments a helper child is started with. The
// child never reaches the test runner; should the dispatch ever miss it, it
// runs no test instead of the whole suite.
var hookWorkHelperArgs = []string{"-test.run=^$"}

// dispatchHookWorkHelper runs this process as the helper hookWorkHelperEnv
// names and returns its exit status, or reports false when this process is not
// a helper.
func dispatchHookWorkHelper() (int, bool) {
	mode := os.Getenv(hookWorkHelperEnv)
	if mode == "" {
		return 0, false
	}
	if started := os.Getenv(hookWorkHelperStartedEnv); started != "" {
		if err := os.WriteFile(started, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 90, true
		}
	}
	switch mode {
	case "print":
		fmt.Fprintln(os.Stdout, "helper stdout")
		fmt.Fprintln(os.Stderr, "helper stderr")
		return 0, true
	case "fail":
		fmt.Fprintln(os.Stderr, "helper failed")
		return 3, true
	case "stall":
		time.Sleep(time.Minute)
		return 0, true
	case "stall-ignoring-stop":
		signal.Ignore(syscall.SIGTERM)
		time.Sleep(time.Minute)
		return 0, true
	case "run-stalled-work":
		// Stands in for bd: it runs hook work that stalls, as a hook lane
		// would, until the test ends it.
		work, err := newHelperHookWork("stall-ignoring-stop", os.Getenv(hookWorkHelperChildStartedEnv))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 92, true
		}
		_, err = work.run()
		fmt.Fprintf(os.Stderr, "run returned: %v\n", err)
		return 0, true
	default:
		fmt.Fprintf(os.Stderr, "unknown %s %q\n", hookWorkHelperEnv, mode)
		return 91, true
	}
}

// hookWorkHelperEnviron is the environment of a helper child: this process's
// without Bazel's sharding variables and without TEST_TIMEOUT, plus extra.
// rules_go's generated test main registers a no-op SIGTERM handler whenever
// TEST_TIMEOUT is set, so a helper that inherited it would survive the stop
// request, and under Bazel the stalled-child case would only ever see the
// SIGKILL fallback.
func hookWorkHelperEnviron(extra ...string) []string {
	var env []string
	for _, kv := range bazeltest.ShardFreeEnv(os.Environ()) {
		if !strings.HasPrefix(kv, "TEST_TIMEOUT=") {
			env = append(env, kv)
		}
	}
	return append(env, extra...)
}

// newHelperHookWork is hook work whose child is this test binary acting as
// mode. The child writes its PID to started when that is not empty.
func newHelperHookWork(mode, started string) (hookWork, error) {
	executable, err := os.Executable()
	if err != nil {
		return hookWork{}, fmt.Errorf("resolve test executable: %w", err)
	}
	return hookWork{
		path: executable,
		args: hookWorkHelperArgs,
		env: hookWorkHelperEnviron(
			hookWorkHelperEnv+"="+mode,
			hookWorkHelperStartedEnv+"="+started),
	}, nil
}

// helperHookWork is newHelperHookWork for a test.
func helperHookWork(t *testing.T, mode, started string) hookWork {
	t.Helper()
	work, err := newHelperHookWork(mode, started)
	if err != nil {
		t.Fatal(err)
	}
	return work
}

func TestHookWorkRun(t *testing.T) {
	// A budget no test here should reach, whatever the caller's environment
	// holds; the stalled-child case lowers it.
	t.Setenv(hookWorkTimeoutEnv, "120")

	t.Run("returns what the child printed", func(t *testing.T) {
		out, err := helperHookWork(t, "print", "").run()
		if err != nil {
			t.Fatalf("run() error = %v, want nil\noutput:\n%s", err, out)
		}
		for _, want := range []string{"helper stdout", "helper stderr"} {
			if !strings.Contains(string(out), want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("hands standard error to the caller's writer", func(t *testing.T) {
		var stderr bytes.Buffer
		work := helperHookWork(t, "print", "")
		work.stderr = &stderr
		out, err := work.run()
		if err != nil {
			t.Fatalf("run() error = %v, want nil", err)
		}
		if !strings.Contains(string(out), "helper stdout") || strings.Contains(string(out), "helper stderr") {
			t.Errorf("output = %q, want standard output only", out)
		}
		if !strings.Contains(stderr.String(), "helper stderr") {
			t.Errorf("the caller's writer got %q, want the child's standard error", stderr.String())
		}
	})

	t.Run("reports the child's failure", func(t *testing.T) {
		out, err := helperHookWork(t, "fail", "").run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
			t.Fatalf("run() error = %v, want the child's exit status 3", err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a child that failed on its own was reported as out of budget: %v", err)
		}
		if !strings.Contains(string(out), "helper failed") {
			t.Errorf("output missing the child's message:\n%s", out)
		}
	})

	t.Run("reports a child that cannot start", func(t *testing.T) {
		work := helperHookWork(t, "print", "")
		work.path = filepath.Join(t.TempDir(), "no-such-bd")
		if _, err := work.run(); err == nil {
			t.Fatal("run() error = nil for an executable that does not exist")
		}
	})

	t.Run("stops a child that outlives the budget", func(t *testing.T) {
		t.Setenv(hookWorkTimeoutEnv, "3")
		started := filepath.Join(t.TempDir(), "started")

		begin := time.Now()
		_, err := helperHookWork(t, "stall", started).run()
		elapsed := time.Since(begin)

		if _, statErr := os.Stat(started); statErr != nil {
			t.Fatalf("the child never ran, so the test proves nothing: %v (run() error = %v)", statErr, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("run() error = %v, want one that is context.DeadlineExceeded", err)
		}
		if want := "did not finish within 3s and was stopped (raise BEADS_HOOK_TIMEOUT to wait longer)"; err.Error() != want {
			t.Errorf("run() error = %q, want %q", err, want)
		}
		// The child obeys SIGTERM, so it must end on the stop request, well
		// before the SIGKILL fallback would fire; the TERM-ignoring child has
		// its own tests.
		if limit := 3*time.Second + hookWorkKillAfter; elapsed >= limit {
			t.Errorf("the stalled child held run() for %s; one that obeys SIGTERM must end before the SIGKILL fallback at %s", elapsed, limit)
		}
	})
}
