package creds

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// inflight reports whether command has a run in the in-flight table.
func inflight(command string) bool {
	credCacheMu.Lock()
	defer credCacheMu.Unlock()
	_, ok := credInflight[command]
	return ok
}

// cancelObservingRunner blocks until release closes (printing tok) or the
// run's context ends, which it reports on canceled. runs counts the runs.
func cancelObservingRunner(release <-chan struct{}, canceled chan<- struct{}, runs *atomic.Int32, tok string) func(context.Context, string) ([]byte, error) {
	return func(ctx context.Context, _ string) ([]byte, error) {
		n := runs.Add(1)
		if n > 1 {
			return []byte(tok + "-fresh"), nil
		}
		select {
		case <-release:
			return []byte(tok), nil
		case <-ctx.Done():
			close(canceled)
			return nil, ctx.Err()
		}
	}
}

// TestARunEveryCallerLeftIsCanceled: when the last caller waiting on a run
// gives up, the run's context is canceled (exec.CommandContext then kills the
// helper), the run leaves the in-flight table, and the next resolve starts a
// fresh run instead of joining the dying one.
func TestARunEveryCallerLeftIsCanceled(t *testing.T) {
	resetCache(t)
	const cmd = "helper --abandon"
	release := make(chan struct{})
	defer close(release)
	canceled := make(chan struct{})
	var runs atomic.Int32
	credRunner = cancelObservingRunner(release, canceled, &runs, "canary-abandon")

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _, _ = CommandSource{Command: cmd}.Resolve(leaderCtx) }()
	waitForRun(t, cmd)
	go func() { defer wg.Done(); _, _, _ = CommandSource{Command: cmd}.Resolve(waiterCtx) }()
	waitForWaiters(t, cmd, 1)

	cancelLeader()
	select {
	case <-canceled:
		t.Fatal("the run was canceled while a caller still waited on it")
	case <-time.After(100 * time.Millisecond):
	}
	cancelWaiter()
	wg.Wait()

	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the run kept going after every caller left")
	}
	if inflight(cmd) {
		t.Error("an abandoned run is still in the in-flight table")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := CommandSource{Command: cmd}.Resolve(ctx)
	if err != nil || c.Value != "canary-abandon-fresh" {
		t.Fatalf("resolve after the abandonment = %q, %v; want a fresh run", c.Value, err)
	}
}

// TestAnAbandonedRunsLateSuccessIsNotCached: a run that completes after it was
// abandoned does not overwrite what a newer run cached.
func TestAnAbandonedRunsLateSuccessIsNotCached(t *testing.T) {
	resetCache(t)
	const cmd = "helper --late"
	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	credRunner = func(context.Context, string) ([]byte, error) {
		if runs.Add(1) == 1 {
			close(started)
			<-release // ignores its context: completes after abandonment
			return []byte("canary-stale"), nil
		}
		return []byte("canary-new"), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _, _, _ = CommandSource{Command: cmd}.Resolve(ctx) }()
	<-started
	credCacheMu.Lock()
	stale := credInflight[cmd]
	credCacheMu.Unlock()
	cancel()
	<-done
	freshCtx, cancelFresh := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFresh()
	c, _, err := CommandSource{Command: cmd}.Resolve(freshCtx)
	close(release)
	if err != nil || c.Value != "canary-new" {
		t.Fatalf("fresh resolve = %q, %v; want a fresh run, not the abandoned one", c.Value, err)
	}
	select {
	case <-stale.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the abandoned run never finished")
	}
	credCacheMu.Lock()
	got := credCache[cmd].token
	credCacheMu.Unlock()
	if got != "canary-new" {
		t.Fatalf("cache = %q after the abandoned run finished, want canary-new", got)
	}
}

// waitForRun blocks until cmd has a run in flight.
func waitForRun(t *testing.T, cmd string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if inflight(cmd) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no run of %q started", cmd)
}

// TestAnAbandonedHelperIsKilled: with the real shell runner, a helper whose
// every caller left is killed before it can finish: its marker file is never
// written. The control run, which nobody abandons, writes it.
func TestAnAbandonedHelperIsKilled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	resetCache(t)
	dir := t.TempDir()
	helper := func(marker string) string {
		return "sleep 1; touch '" + marker + "'; echo canary-killed-tok"
	}

	control := filepath.Join(dir, "control")
	if c, _, err := (CommandSource{Command: helper(control)}).Resolve(context.Background()); err != nil || c.Value != "canary-killed-tok" {
		t.Fatalf("control run = %q, %v", c.Value, err)
	}
	if _, err := os.Stat(control); err != nil {
		t.Fatalf("the control helper wrote no marker: %v", err)
	}

	marker := filepath.Join(dir, "abandoned")
	cmd := helper(marker)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, _, err := (CommandSource{Command: cmd}).Resolve(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("resolve = %v, want the caller's deadline", err)
	}
	time.Sleep(2 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the helper ran to completion after every caller left")
	}
}

// TestABackgroundChildHoldingStdoutDoesNotHoldTheRun: a child the helper
// leaves behind with its stdout no longer keeps the run alive past the
// helper's own exit plus WaitDelay, or past the timeout plus WaitDelay when
// the helper itself hangs.
func TestABackgroundChildHoldingStdoutDoesNotHoldTheRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	resetCache(t)
	origTimeout, origDelay := credCommandTimeout, credCommandWaitDelay
	credCommandTimeout, credCommandWaitDelay = 500*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { credCommandTimeout, credCommandWaitDelay = origTimeout, origDelay })
	// slack covers process start-up on a loaded runner; the children live
	// 10 s, so a run they held would blow through it.
	const slack = 3 * time.Second

	t.Run("helper exits, child lingers", func(t *testing.T) {
		start := time.Now()
		c, _, err := CommandSource{Command: "echo canary-wd-tok; sleep 10 &"}.Resolve(context.Background())
		if err != nil || c.Value != "canary-wd-tok" {
			t.Fatalf("resolve = %q, %v; want the token the helper printed before exiting", c.Value, err)
		}
		if el := time.Since(start); el > credCommandWaitDelay+slack {
			t.Errorf("resolve took %v, want at most WaitDelay (%v) plus slack", el, credCommandWaitDelay)
		}
	})

	t.Run("helper hangs, child holds stdout", func(t *testing.T) {
		start := time.Now()
		_, _, err := CommandSource{Command: "sleep 10 & sleep 10"}.Resolve(context.Background())
		if err == nil {
			t.Fatal("a hung helper produced no error")
		}
		if el := time.Since(start); el > credCommandTimeout+credCommandWaitDelay+slack {
			t.Errorf("resolve took %v, want at most timeout (%v) plus WaitDelay (%v) plus slack", el, credCommandTimeout, credCommandWaitDelay)
		}
		if strings.Contains(err.Error(), "canary") {
			t.Errorf("error quotes output: %v", err)
		}
	})
}

// TestARunPanicKeepsItsStack: the panic re-raised in the caller that started
// the run carries the run goroutine's stack and still unwraps to the value.
func TestARunPanicKeepsItsStack(t *testing.T) {
	resetCache(t)
	sentinel := errors.New("canary: runner sentinel")
	credRunner = func(context.Context, string) ([]byte, error) { panic(sentinel) }
	recovered := func() (r any) {
		defer func() { r = recover() }()
		_, _, _ = CommandSource{Command: "helper --panic-stack"}.Resolve(context.Background())
		return nil
	}()
	err, ok := recovered.(error)
	if !ok {
		t.Fatalf("recovered %T, want an error", recovered)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("the re-raised panic does not unwrap to the runner's value: %v", err)
	}
	if !strings.Contains(err.Error(), "goroutine") || !strings.Contains(err.Error(), "run_cancel_test.go") {
		t.Errorf("the re-raised panic has no run stack:\n%v", err)
	}
}

// TestAStaleRunDoesNotDeleteANewerRun: run A is abandoned, run B starts, then
// A finishes. A's cleanup must leave B's in-flight entry alone, so a third
// caller joins B instead of starting a third concurrent helper run.
func TestAStaleRunDoesNotDeleteANewerRun(t *testing.T) {
	resetCache(t)
	const cmd = "helper --stale-delete"
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	startedA, startedB := make(chan struct{}), make(chan struct{})
	var runs atomic.Int32
	credRunner = func(context.Context, string) ([]byte, error) {
		switch runs.Add(1) {
		case 1:
			close(startedA)
			<-releaseA // ignores its context: finishes after B started
			return []byte("canary-A"), nil
		case 2:
			close(startedB)
			<-releaseB
			return []byte("canary-B"), nil
		default:
			return []byte("canary-C"), nil
		}
	}
	ctxA, cancelA := context.WithCancel(context.Background())
	doneA := make(chan struct{})
	go func() { defer close(doneA); _, _, _ = CommandSource{Command: cmd}.Resolve(ctxA) }()
	<-startedA
	credCacheMu.Lock()
	callA := credInflight[cmd]
	credCacheMu.Unlock()
	cancelA()
	<-doneA

	resB := make(chan string, 1)
	go func() {
		c, _, _ := CommandSource{Command: cmd}.Resolve(context.Background())
		resB <- c.Value
	}()
	<-startedB
	close(releaseA)
	<-callA.done // A's cleanup ran while B is in flight

	resC := make(chan string, 1)
	go func() {
		c, _, _ := CommandSource{Command: cmd}.Resolve(context.Background())
		resC <- c.Value
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && runs.Load() < 3 {
		credCacheMu.Lock()
		joined := credInflight[cmd] != nil && credInflight[cmd].waiters >= 1
		credCacheMu.Unlock()
		if joined {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(releaseB)
	b, c := <-resB, <-resC
	if n := runs.Load(); n != 2 || b != "canary-B" || c != "canary-B" {
		t.Fatalf("runs=%d B=%q C=%q; want 2 runs and C joining B", n, b, c)
	}
}

// TestALateLeaverKeepsANewerRun: a caller that leaves a run which already
// completed (its select picked ctx.Done over a closed done) must neither
// delete nor cancel a newer run of the same command.
func TestALateLeaverKeepsANewerRun(t *testing.T) {
	const cmd = "helper --late-leave"
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	done := make(chan struct{})
	close(done)
	callA := &credCall{done: done, ctx: ctxA, cancel: cancelA, remaining: 1}
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	callB := &credCall{done: make(chan struct{}), ctx: ctxB, cancel: cancelB, remaining: 1}
	credCacheMu.Lock()
	credInflight[cmd] = callB
	credCacheMu.Unlock()
	defer func() { credCacheMu.Lock(); delete(credInflight, cmd); credCacheMu.Unlock() }()

	callA.leave(cmd)

	credCacheMu.Lock()
	got := credInflight[cmd]
	credCacheMu.Unlock()
	if got != callB {
		t.Fatal("a late leaver of a finished run deleted the newer run's in-flight entry")
	}
	if ctxB.Err() != nil {
		t.Fatal("a late leaver canceled the newer run")
	}
}

// TestOnlyAHelpersOwnCleanExitIsSuccess: exec.ErrWaitDelay is the one error
// read as success. A helper that printed a token and then failed, with or
// without a child holding stdout, or that was stopped at the timeout, is an
// error.
func TestOnlyAHelpersOwnCleanExitIsSuccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	resetCache(t)
	origTimeout, origDelay := credCommandTimeout, credCommandWaitDelay
	credCommandTimeout, credCommandWaitDelay = 2*time.Second, 300*time.Millisecond
	t.Cleanup(func() { credCommandTimeout, credCommandWaitDelay = origTimeout, origDelay })
	for _, cmd := range []string{
		"echo canary-exit-tok; exit 3",
		"echo canary-exit-tok; sleep 5 & exit 3",
		"echo canary-exit-tok; sleep 10",
	} {
		if c, _, err := (CommandSource{Command: cmd}).Resolve(context.Background()); err == nil {
			t.Errorf("%q: resolved %q, want an error (the helper failed or was stopped)", cmd, c.Value)
		}
	}
}

// TestAStoppedHelperGetsSIGTERMFirst: on POSIX an abandoned or timed-out
// helper is asked to stop with SIGTERM, so a helper interrupted mid-prompt
// can restore the terminal before it goes; one that ignores it is killed
// WaitDelay later.
func TestAStoppedHelperGetsSIGTERMFirst(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	resetCache(t)
	origTimeout, origDelay := credCommandTimeout, credCommandWaitDelay
	credCommandTimeout, credCommandWaitDelay = 300*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { credCommandTimeout, credCommandWaitDelay = origTimeout, origDelay })
	dir := t.TempDir()

	marker := filepath.Join(dir, "term")
	cmd := "trap \"echo term > '" + marker + "'; exit 1\" TERM; sleep 10 & wait $!"
	if _, _, err := (CommandSource{Command: cmd}).Resolve(context.Background()); err == nil {
		t.Fatal("a timed-out helper produced no error")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the helper's TERM trap did not run: %v", err)
	}

	start := time.Now()
	if _, _, err := (CommandSource{Command: "trap '' TERM; sleep 10 & wait $!; sleep 10"}).Resolve(context.Background()); err == nil {
		t.Fatal("a helper ignoring SIGTERM produced no error")
	}
	if el := time.Since(start); el > credCommandTimeout+credCommandWaitDelay+3*time.Second {
		t.Errorf("a helper ignoring SIGTERM held the run %v", el)
	}
}
