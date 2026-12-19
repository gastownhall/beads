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

const (
	// hookWorkHelperEnv tells TestHookWorkHelperProcess what to do.
	hookWorkHelperEnv = "BD_TEST_HOOK_WORK_HELPER"
	// hookWorkHelperStartedEnv names the file the helper writes its PID to
	// once it runs, so a test can prove the child ran and find it.
	hookWorkHelperStartedEnv = "BD_TEST_HOOK_WORK_HELPER_STARTED"
	// hookWorkHelperChildStartedEnv is hookWorkHelperStartedEnv for the child
	// of a helper that runs hook work itself.
	hookWorkHelperChildStartedEnv = "BD_TEST_HOOK_WORK_HELPER_CHILD_STARTED"
)

// TestHookWorkHelperProcess is the child process the hookWork tests start. As
// a test it does nothing.
func TestHookWorkHelperProcess(t *testing.T) {
	mode := os.Getenv(hookWorkHelperEnv)
	if mode == "" {
		return
	}
	if started := os.Getenv(hookWorkHelperStartedEnv); started != "" {
		if err := os.WriteFile(started, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(90)
		}
	}
	switch mode {
	case "print":
		fmt.Fprintln(os.Stdout, "helper stdout")
		fmt.Fprintln(os.Stderr, "helper stderr")
		os.Exit(0)
	case "fail":
		fmt.Fprintln(os.Stderr, "helper failed")
		os.Exit(3)
	case "stall":
		time.Sleep(time.Minute)
		os.Exit(0)
	case "stall-ignoring-stop":
		signal.Ignore(syscall.SIGTERM)
		time.Sleep(time.Minute)
		os.Exit(0)
	case "run-stalled-work":
		// Stands in for bd: it runs hook work that stalls, as a hook lane
		// would, until the test ends it.
		_, err := helperHookWork(t, "stall-ignoring-stop", os.Getenv(hookWorkHelperChildStartedEnv)).run()
		fmt.Fprintf(os.Stderr, "run returned: %v\n", err)
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "unknown %s %q\n", hookWorkHelperEnv, mode)
		os.Exit(91)
	}
}

// helperHookWork is hook work whose child is this test binary acting as mode.
// The child writes its PID to started when that is not empty.
func helperHookWork(t *testing.T, mode, started string) hookWork {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	return hookWork{
		path: executable,
		args: []string{"-test.run=^TestHookWorkHelperProcess$"},
		env: append(bazeltest.ShardFreeEnv(os.Environ()),
			hookWorkHelperEnv+"="+mode,
			hookWorkHelperStartedEnv+"="+started),
	}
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
		if limit := 3*time.Second + hookWorkKillAfter + 5*time.Second; elapsed > limit {
			t.Errorf("the stalled child held run() for %s, want under %s", elapsed, limit)
		}
	})
}
