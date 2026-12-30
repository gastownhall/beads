package creds

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// countingRunner stubs the helper: each run prints canary-tok-<n> with an
// hour of validity, so only an invalidation can make the cache run it again.
func countingRunner(t *testing.T) *int {
	t.Helper()
	calls := new(int)
	credRunner = func(context.Context, string) ([]byte, error) {
		*calls++
		return []byte(fmt.Sprintf(`{"token":"canary-tok-%d","expirationTimestamp":%q}`, *calls,
			time.Now().Add(time.Hour).Format(time.RFC3339))), nil
	}
	return calls
}

func TestInvalidateIfForcesOneRerunWhenTheCacheHoldsTheRefusedToken(t *testing.T) {
	resetCache(t)
	calls := countingRunner(t)
	src := CommandSource{Command: "helper --a", Kind: KindIdentity}

	first, _, err := src.Resolve(context.Background())
	if err != nil || first.Value != "canary-tok-1" {
		t.Fatalf("first resolve = %q, %v", first.Value, err)
	}
	src.InvalidateIf("canary-tok-1")
	second, _, err := src.Resolve(context.Background())
	if err != nil || second.Value != "canary-tok-2" {
		t.Fatalf("resolve after invalidation = %q, %v; want a fresh run", second.Value, err)
	}
	if _, _, err := src.Resolve(context.Background()); err != nil || *calls != 2 {
		t.Fatalf("a third resolve ran the helper again: calls=%d err=%v; want the re-minted token cached", *calls, err)
	}
}

func TestInvalidateIfIsANoOpOnAStaleCompare(t *testing.T) {
	resetCache(t)
	calls := countingRunner(t)
	src := CommandSource{Command: "helper --b", Kind: KindIdentity}
	if _, _, err := src.Resolve(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Another request already re-minted, or the refusal was for some other
	// token: the cached one stays.
	src.InvalidateIf("canary-tok-0")
	src.InvalidateIf("")
	CommandSource{Command: "some other command"}.InvalidateIf("canary-tok-1")
	got, _, err := src.Resolve(context.Background())
	if err != nil || got.Value != "canary-tok-1" || *calls != 1 {
		t.Fatalf("resolve = %q, calls=%d, err=%v; want the cached token and no re-run", got.Value, *calls, err)
	}
}

func TestCommandSourceIsAnInvalidator(t *testing.T) {
	resetCache(t)
	calls := countingRunner(t)
	src := CommandSource{Command: "helper --c", Kind: KindIdentity}
	if _, _, err := src.Resolve(context.Background()); err != nil {
		t.Fatal(err)
	}
	var inv Invalidator = src
	inv.InvalidateIf("canary-tok-1")
	if _, _, err := src.Resolve(context.Background()); err != nil || *calls != 2 {
		t.Fatalf("calls=%d err=%v; want the invalidated entry re-run once", *calls, err)
	}
	// An unconfigured source has nothing to drop, and must not panic.
	CommandSource{}.InvalidateIf("canary-tok-2")
}

// TestConcurrentResolvesOfOneCommandRunItOnce: resolves of the same command
// that miss the cache together share one run, so separate providers (one per
// dialed client) re-mint once after a burst of 401s, not once each.
func TestConcurrentResolvesOfOneCommandRunItOnce(t *testing.T) {
	resetCache(t)
	var mu sync.Mutex
	calls := 0
	release := make(chan struct{})
	credRunner = func(context.Context, string) ([]byte, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		<-release
		return []byte(`{"token":"canary-sf","expires_in":3600}`), nil
	}
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cred, _, err := CommandSource{Command: "helper --sf"}.Resolve(context.Background())
			if err == nil && cred.Value != "canary-sf" {
				err = fmt.Errorf("value %q", cred.Value)
			}
			errs <- err
		}()
	}
	waitForWaiters(t, "helper --sf", n-1)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if calls != 1 {
		t.Errorf("the helper ran %d times, want 1", calls)
	}
}

// TestAWaiterHonoursItsOwnContext: a resolve that joined another's run stops
// waiting when its own context ends.
func TestAWaiterHonoursItsOwnContext(t *testing.T) {
	resetCache(t)
	release := make(chan struct{})
	started := make(chan struct{})
	credRunner = func(context.Context, string) ([]byte, error) {
		close(started)
		<-release
		return []byte("canary-late"), nil
	}
	defer close(release)
	go func() { _, _, _ = CommandSource{Command: "helper --ctx"}.Resolve(context.Background()) }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := (CommandSource{Command: "helper --ctx"}).Resolve(ctx); err == nil {
		t.Fatal("a canceled waiter still waited for the run")
	}
}

// blockingRunner behaves like exec.CommandContext: a run ends when release
// closes (printing tok) or when the run's own context ends.
func blockingRunner(started chan<- struct{}, release <-chan struct{}, tok string) func(context.Context, string) ([]byte, error) {
	return func(ctx context.Context, _ string) ([]byte, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return []byte(tok), nil
		case <-ctx.Done():
			return nil, fmt.Errorf("signal: killed (%w)", ctx.Err())
		}
	}
}

// joinAfterLeader starts a leader resolve with leaderCtx, waits for the run,
// then resolves cmd as a waiter with waiterCtx under label, releasing the run
// after the leader has given up.
func joinAfterLeader(t *testing.T, cmd, label string, leaderCtx context.Context, cancelLeader func(), waiterCtx context.Context) (Credential, error) {
	t.Helper()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	credRunner = blockingRunner(started, release, "canary-sf-joined")
	leaderDone := make(chan error, 1)
	go func() {
		_, _, err := CommandSource{Command: cmd, Label: "BEADS_HTTP_TOKEN_COMMAND"}.Resolve(leaderCtx)
		leaderDone <- err
	}()
	<-started
	type result struct {
		cred Credential
		err  error
	}
	waiter := make(chan result, 1)
	go func() {
		c, _, err := CommandSource{Command: cmd, Label: label}.Resolve(waiterCtx)
		waiter <- result{c, err}
	}()
	waitForWaiters(t, cmd, 1)
	if cancelLeader != nil {
		cancelLeader()
	}
	if err := <-leaderDone; err == nil {
		t.Error("the leader's own context ended, yet it did not return its error")
	}
	close(release)
	select {
	case r := <-waiter:
		return r.cred, r.err
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never returned")
		return Credential{}, nil
	}
}

func TestALeaderCanceledDoesNotFailAHealthyWaiter(t *testing.T) {
	resetCache(t)
	leaderCtx, cancel := context.WithCancel(context.Background())
	c, err := joinAfterLeader(t, "helper --leader-cancel", "", leaderCtx, cancel, context.Background())
	if err != nil || c.Value != "canary-sf-joined" {
		t.Fatalf("waiter = %q, %v; want the run's token", c.Value, err)
	}
}

func TestALeadersShortDeadlineIsNotTheWaiters(t *testing.T) {
	resetCache(t)
	// The waiter must join before the leader's deadline: a run whose last
	// caller leaves is abandoned (canceled and killed), and a waiter that
	// arrived after that would start a run of its own. Two seconds leaves a
	// stalled CI runner room to start the waiter.
	leaderCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	waiterCtx, cancelW := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelW()
	c, err := joinAfterLeader(t, "helper --leader-deadline", "", leaderCtx, nil, waiterCtx)
	if err != nil || c.Value != "canary-sf-joined" {
		t.Fatalf("waiter = %q, %v; want the run's token", c.Value, err)
	}
}

func TestAnHTTPCallerCancelingDoesNotFailADoltCaller(t *testing.T) {
	resetCache(t)
	leaderCtx, cancel := context.WithCancel(context.Background())
	c, err := joinAfterLeader(t, "helper --shared", "BEADS_DOLT_CREDENTIAL_COMMAND", leaderCtx, cancel, context.Background())
	if err != nil || c.Value != "canary-sf-joined" || c.Source != "BEADS_DOLT_CREDENTIAL_COMMAND" {
		t.Fatalf("Dolt caller = %q from %q, %v; want the run's token", c.Value, c.Source, err)
	}
}

// TestAPanickingRunDoesNotWedgeTheCommand: the panic reaches the caller, and
// the next resolve of the command runs the helper again and succeeds.
func TestAPanickingRunDoesNotWedgeTheCommand(t *testing.T) {
	resetCache(t)
	var mu sync.Mutex
	calls := 0
	credRunner = func(context.Context, string) ([]byte, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			panic("canary: runner panicked")
		}
		return []byte("canary-after-panic"), nil
	}
	const cmd = "helper --panic"
	recovered := func() (r any) {
		defer func() { r = recover() }()
		_, _, _ = CommandSource{Command: cmd}.Resolve(context.Background())
		return nil
	}()
	if recovered == nil {
		t.Fatal("the runner's panic did not reach the caller")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := CommandSource{Command: cmd}.Resolve(ctx)
	if err != nil || c.Value != "canary-after-panic" {
		t.Fatalf("resolve after the panic = %q, %v; want a fresh run", c.Value, err)
	}
}

// TestAWaiterOfAPanickingRunGetsAnError: a resolve that joined a run that
// panicked gets an error, never an empty token with a nil error.
func TestAWaiterOfAPanickingRunGetsAnError(t *testing.T) {
	resetCache(t)
	started := make(chan struct{})
	release := make(chan struct{})
	credRunner = func(context.Context, string) ([]byte, error) {
		close(started)
		<-release
		panic("canary: runner panicked")
	}
	const cmd = "helper --panic-waiter"
	go func() {
		defer func() { _ = recover() }()
		_, _, _ = CommandSource{Command: cmd}.Resolve(context.Background())
	}()
	<-started
	type result struct {
		cred Credential
		err  error
	}
	got := make(chan result, 1)
	go func() {
		c, _, err := CommandSource{Command: cmd}.Resolve(context.Background())
		got <- result{c, err}
	}()
	waitForWaiters(t, cmd, 1)
	close(release)
	r := <-got
	if r.err == nil {
		t.Fatalf("a waiter of a panicked run got %q and no error", r.cred.Value)
	}
}

// waitForWaiters blocks until n resolves have joined cmd's in-flight run.
func waitForWaiters(t *testing.T, cmd string, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		credCacheMu.Lock()
		call, ok := credInflight[cmd]
		joined := ok && call.waiters >= n
		credCacheMu.Unlock()
		if joined {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("%d resolves never joined the run of %q", n, cmd)
}
