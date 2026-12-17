package creds

import (
	"context"
	"fmt"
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
