//go:build !windows

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// A stalled hook child is stopped together with the processes it started: a
// git or dolt the child was waiting on must not outlive it. The stand-in
// starts a descendant that ignores SIGTERM, which only the kill of the
// child's whole process group ends.
func TestImportJSONLForSync_StalledImportStopsItsDescendants(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	started := importHookFixture(t, "( trap '' TERM; exec sleep 60 ) &\n"+
		"echo $! > '"+pidFile+"'\n"+
		"trap '' TERM\n"+
		"exec sleep 61\n")

	stderr := captureHookStderr(t, func() { importJSONLForSync("post-merge") })

	if _, err := os.Stat(started); err != nil {
		t.Fatalf("the bd import stand-in never ran, so the test proves nothing: %v\nstderr:\n%s", err, stderr)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("the stand-in never recorded its descendant: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("descendant pid %q: %v", raw, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	if !waitForProcessGone(pid, 5*time.Second) {
		t.Errorf("descendant %d of the stalled import is still running after the hook returned", pid)
	}
}

// The child leads its own process group, so a Ctrl-C at the terminal no
// longer reaches it directly. bd's own shutdown on that signal must stop it:
// the budget derives from the root context, which the first SIGINT, SIGTERM
// or SIGHUP cancels (setupGracefulShutdown).
func TestImportJSONLForSync_ShutdownSignalStopsTheImport(t *testing.T) {
	started := importHookFixture(t, "trap '' TERM\nexec sleep 60\n")
	t.Setenv(hookWorkTimeoutEnv, "30")
	ctx, cancel := context.WithCancel(context.Background())
	setRootContext(ctx, cancel)
	t.Cleanup(func() { cancel(); setRootContext(nil, nil) })
	time.AfterFunc(500*time.Millisecond, cancel)

	begin := time.Now()
	stderr := captureHookStderr(t, func() { importJSONLForSync("post-merge") })
	elapsed := time.Since(begin)

	if _, err := os.Stat(started); err != nil {
		t.Fatalf("the bd import stand-in never ran, so the test proves nothing: %v\nstderr:\n%s", err, stderr)
	}
	if limit := 10 * time.Second; elapsed > limit {
		t.Errorf("import held the hook for %s after a shutdown at 0.5s, want under %s", elapsed, limit)
	}
	if strings.Contains(stderr, "did not finish") {
		t.Errorf("a shutdown was reported as the budget running out:\n%s", stderr)
	}
}

// Ctrl-\ ends bd through the Go runtime: bd does not handle SIGQUIT. The hook
// child is outside the terminal's foreground process group, so the signal does
// not reach it, and bd has to stop it before it goes. The stand-in for bd is
// this test binary running hook work whose child ignores SIGTERM, under a
// budget far longer than the test.
func TestHookWorkRun_SIGQUITStopsTheChildBeforeBdEnds(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	started := filepath.Join(t.TempDir(), "child-started")
	bd := exec.Command(executable, "-test.run=^TestHookWorkHelperProcess$")
	bd.Env = append(bazeltest.ShardFreeEnv(os.Environ()),
		hookWorkHelperEnv+"=run-stalled-work",
		hookWorkHelperChildStartedEnv+"="+started,
		hookWorkTimeoutEnv+"=120")
	var stderr bytes.Buffer
	bd.Stderr = &stderr
	if err := bd.Start(); err != nil {
		t.Fatalf("start the bd stand-in: %v", err)
	}
	ended := make(chan error, 1)
	go func() { ended <- bd.Wait() }()
	t.Cleanup(func() { _ = bd.Process.Kill() })

	child := waitForPIDFile(t, started, 30*time.Second)
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })

	if err := bd.Process.Signal(syscall.SIGQUIT); err != nil {
		t.Fatalf("signal the bd stand-in: %v", err)
	}

	select {
	case err := <-ended:
		if err == nil {
			t.Errorf("the bd stand-in exited 0 after SIGQUIT:\n%s", stderr.String())
		}
	case <-time.After(hookWorkKillAfter + 15*time.Second):
		t.Fatalf("the bd stand-in is still running after SIGQUIT:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "SIGQUIT: quit") {
		t.Errorf("the bd stand-in did not end through the runtime's SIGQUIT handling:\n%s", stderr.String())
	}
	if !waitForProcessGone(child, 5*time.Second) {
		t.Errorf("hook child %d is still running after bd ended on SIGQUIT", child)
	}
}

// waitForPIDFile returns the PID a helper process wrote to path.
func waitForPIDFile(t *testing.T, path string, limit time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		if raw, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no PID appeared in %s within %s", path, limit)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitForProcessGone reports whether pid stops existing within limit. A
// zombie counts as gone: it has exited, and its reaper may be the test
// process itself (a Bazel sandbox's PID namespace), which never waits for it.
func waitForProcessGone(pid int, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		if processGone(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func processGone(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	if runtime.GOOS != "linux" {
		return false
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return true
	}
	// /proc/<pid>/stat is "pid (comm) state ...": the state follows the last ')'.
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	return len(fields) > 0 && fields[0] == "Z"
}
