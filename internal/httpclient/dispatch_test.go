// Contributed by gascity from bd-enterprise (internal/enterprise/httpstore/dispatch_test.go@49d1df2f6)
// to OSS beads under the MIT license.
package httpclient

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/issueops"
)

// busyThenOK answers with a 503 for the first busyCount Do calls and succeeds
// after, recording how many times it was dialed. It is the dispatch retry's
// double: a real server's slot pressure clears the same way.
type busyThenOK struct {
	busyCount  int
	retryAfter time.Duration
	calls      int
}

func (b *busyThenOK) do(_ context.Context, req wire.Request, _ any) error {
	b.calls++
	if b.calls <= b.busyCount {
		return &wire.ProblemError{
			Op:         req.Op,
			Status:     http.StatusServiceUnavailable,
			Err:        wire.ErrBusy,
			RetryAfter: b.retryAfter,
		}
	}
	return nil
}

func retryTestStore(t *testing.T, do func(context.Context, wire.Request, any) error) *Store {
	t.Helper()
	w := &fakeWire{
		res:       &apigen.ContextResponse{},
		preflight: func(context.Context, string) error { return nil },
		do:        do,
	}
	return New(testTarget(t), w, nil)
}

func readRequest() wire.Request {
	return wire.Request{Op: wire.OpListReadyWork, Method: http.MethodGet, Path: wire.PathReady}
}

// TestDispatchRetriesIdempotentReadsOnBusy: a GET that a 503 turned away comes
// back, honors the server's Retry-After, and succeeds once the slot frees.
func TestDispatchRetriesIdempotentReadsOnBusy(t *testing.T) {
	server := &busyThenOK{busyCount: 2, retryAfter: time.Millisecond}
	s := retryTestStore(t, server.do)

	if err := s.dispatch(context.Background(), readRequest(), nil); err != nil {
		t.Fatalf("dispatch: %v, want the retry to succeed", err)
	}
	if server.calls != 3 {
		t.Errorf("Do called %d times, want 3 (one dial plus two retries)", server.calls)
	}
}

// TestDispatchCapsIdempotentRetries: a server that stays busy is not dialed
// forever. The bound is one dial plus maxIdempotentRetries, and the 503 is what
// the caller finally sees.
func TestDispatchCapsIdempotentRetries(t *testing.T) {
	server := &busyThenOK{busyCount: 100, retryAfter: time.Millisecond}
	s := retryTestStore(t, server.do)

	err := s.dispatch(context.Background(), readRequest(), nil)
	if !errors.Is(err, wire.ErrBusy) {
		t.Fatalf("dispatch = %v, want the busy error once the retries are spent", err)
	}
	if server.calls != 1+maxIdempotentRetries {
		t.Errorf("Do called %d times, want %d (one dial plus the capped retries)", server.calls, 1+maxIdempotentRetries)
	}
}

// TestDispatchRetriesAReadOnPostOnBusy: a read carried on POST that marks
// itself Idempotent comes back after a 503 the way a GET does. That the batch
// get marks itself is TestGetManyRetriesTheBatchGetOnBusy's.
func TestDispatchRetriesAReadOnPostOnBusy(t *testing.T) {
	server := &busyThenOK{busyCount: 1, retryAfter: time.Millisecond}
	s := retryTestStore(t, server.do)

	read := wire.Request{Op: wire.OpBatchGetIssues, Method: http.MethodPost, Path: wire.PathIssuesBatchGet, Idempotent: true}
	if err := s.dispatch(context.Background(), read, nil); err != nil {
		t.Fatalf("dispatch: %v, want the retry to succeed", err)
	}
	if server.calls != 2 {
		t.Errorf("Do called %d times, want 2 (one dial plus one retry)", server.calls)
	}
}

// TestGetManyRetriesTheBatchGetOnBusy: the batch get is a read dialed as a
// POST, so it is replayable only because it says so (Idempotent). Through
// GetMany it comes back after a 503, and what it sends is replayable for the
// wire's stall retry too.
func TestGetManyRetriesTheBatchGetOnBusy(t *testing.T) {
	token, _ := wire.CapabilityFor(wire.OpBatchGetIssues)
	server := &busyThenOK{busyCount: 1, retryAfter: time.Millisecond}
	var sent []wire.Request
	w := &fakeWire{
		res:       &apigen.ContextResponse{Capabilities: []string{token}},
		preflight: func(context.Context, string) error { return nil },
		do: func(ctx context.Context, req wire.Request, out any) error {
			sent = append(sent, req)
			return server.do(ctx, req, out)
		},
	}
	g := &httpBatchGetter{store: New(testTarget(t), w, nil)}

	if _, err := g.GetMany(context.Background(), issueops.GetManyRequest{IDs: []string{"bd-1"}}); err != nil {
		t.Fatalf("GetMany: %v, want the busy batch get retried", err)
	}
	if server.calls != 2 {
		t.Errorf("Do called %d times, want 2 (one dial plus one retry)", server.calls)
	}
	for _, req := range sent {
		if req.Op != wire.OpBatchGetIssues || req.Method != http.MethodPost || !req.Replayable() {
			t.Errorf("sent %s %s (replayable %v), want the batch get as a replayable POST", req.Method, req.Op, req.Replayable())
		}
	}
}

// TestDispatchDoesNotRetryWrites: a non-idempotent write is dialed exactly once
// on a 503, because its first attempt may have committed before the server ran
// out of slots and a resend would double-apply it.
func TestDispatchDoesNotRetryWrites(t *testing.T) {
	server := &busyThenOK{busyCount: 1, retryAfter: time.Millisecond}
	s := retryTestStore(t, server.do)

	write := wire.Request{Op: wire.OpClaimIssue, Method: http.MethodPost, Path: "/v0/beads/issues/bd-1:claim"}
	err := s.dispatch(context.Background(), write, nil)
	if !errors.Is(err, wire.ErrBusy) {
		t.Fatalf("dispatch = %v, want the busy error unretried", err)
	}
	if server.calls != 1 {
		t.Errorf("a write was dialed %d times on a 503, want exactly 1", server.calls)
	}
}

// TestDispatchDoesNotRetryNonBusyReads: a read is retried only for the 503 busy
// class. A 500 fault is the same request earning the same answer, so it is not
// retried.
func TestDispatchDoesNotRetryNonBusyReads(t *testing.T) {
	var calls int
	s := retryTestStore(t, func(_ context.Context, req wire.Request, _ any) error {
		calls++
		return &wire.ProblemError{Op: req.Op, Status: http.StatusInternalServerError, Err: wire.ErrServerFault}
	})

	err := s.dispatch(context.Background(), readRequest(), nil)
	if !errors.Is(err, wire.ErrServerFault) {
		t.Fatalf("dispatch = %v, want the server fault unretried", err)
	}
	if calls != 1 {
		t.Errorf("a 500 was dialed %d times, want exactly 1", calls)
	}
}

// TestDispatchRetryStopsWhenTheContextIsDone: a caller whose deadline expires
// mid-backoff stops retrying and gets the server's busy answer, not a wait that
// outlives the request.
func TestDispatchRetryStopsWhenTheContextIsDone(t *testing.T) {
	server := &busyThenOK{busyCount: 100, retryAfter: time.Hour} // never clears in time
	s := retryTestStore(t, server.do)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := s.dispatch(ctx, readRequest(), nil)
	if !errors.Is(err, wire.ErrBusy) {
		t.Fatalf("dispatch = %v, want the busy error when the deadline cut the wait short", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("dispatch honored the hour-long Retry-After past the caller's deadline (%s)", elapsed)
	}
	if server.calls != 1 {
		t.Errorf("Do called %d times; the deadline should have stopped the first backoff", server.calls)
	}
}

// rateLimitedThenOK answers the first limitedCount Do calls with a 429, the
// shape a rate-limiting front door answers, and succeeds after.
type rateLimitedThenOK struct {
	limitedCount int
	calls        int
}

func (r *rateLimitedThenOK) do(_ context.Context, req wire.Request, _ any) error {
	r.calls++
	if r.calls <= r.limitedCount {
		return &wire.ProblemError{Op: req.Op, Status: http.StatusTooManyRequests, Code: "RATE_LIMITED", RetryAfter: time.Millisecond}
	}
	return nil
}

// TestDispatchRetriesReadsOnRateLimit: a read a 429 turned away comes back
// within the same bounds as a busy one.
func TestDispatchRetriesReadsOnRateLimit(t *testing.T) {
	server := &rateLimitedThenOK{limitedCount: 2}
	s := retryTestStore(t, server.do)
	if err := s.dispatch(context.Background(), readRequest(), nil); err != nil {
		t.Fatalf("dispatch: %v, want the rate-limited read retried", err)
	}
	if server.calls != 3 {
		t.Errorf("Do called %d times, want 3", server.calls)
	}
}

// TestDispatchDoesNotRetryWritesOnRateLimit: the v0 wire has no idempotency
// key, so a write is sent once whatever the answer.
func TestDispatchDoesNotRetryWritesOnRateLimit(t *testing.T) {
	server := &rateLimitedThenOK{limitedCount: 1}
	s := retryTestStore(t, server.do)
	write := wire.Request{Op: wire.OpClaimIssue, Method: http.MethodPost, Path: "/v0/beads/issues/bd-1:claim"}
	err := s.dispatch(context.Background(), write, nil)
	var prob *wire.ProblemError
	if !errors.As(err, &prob) || !prob.RateLimited() {
		t.Fatalf("dispatch = %v, want the 429 unretried", err)
	}
	if server.calls != 1 {
		t.Errorf("Do called %d times, want 1", server.calls)
	}
}
