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
	InvalidateIf(src.Command, "canary-tok-1")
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
	InvalidateIf(src.Command, "canary-tok-0")
	InvalidateIf(src.Command, "")
	InvalidateIf("some other command", "canary-tok-1")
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
	time.Sleep(50 * time.Millisecond) // let every resolve reach the in-flight run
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
