package wire

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
)

// stubReadRetry replaces the sleep and the jitter for one test: sleeps are
// recorded rather than slept, and the jitter is the given fraction of its
// bound.
func stubReadRetry(t *testing.T, jitterOf func(time.Duration) time.Duration) *[]time.Duration {
	t.Helper()
	var (
		mu    sync.Mutex
		slept []time.Duration
	)
	prevSleep, prevJitter := readRetrySleep, readRetryJitter
	readRetrySleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		slept = append(slept, d)
		mu.Unlock()
		return ctx.Err()
	}
	readRetryJitter = jitterOf
	t.Cleanup(func() { readRetrySleep, readRetryJitter = prevSleep, prevJitter })
	return &slept
}

func noJitter(time.Duration) time.Duration { return 0 }

// maxJitter is the largest jitter readRetryJitterDefault can return.
func maxJitter(n time.Duration) time.Duration { return n - 1 }

func rateLimited(retryAfter time.Duration) error {
	return &ProblemError{Status: http.StatusTooManyRequests, Code: "RATE_LIMITED", RetryAfter: retryAfter}
}

func busy(retryAfter time.Duration) error {
	return &ProblemError{Status: http.StatusServiceUnavailable, Code: "busy", Err: ErrBusy, RetryAfter: retryAfter}
}

// answers returns a send that answers errs in order, then nil, counting calls.
func answers(errs ...error) (func() error, *int) {
	calls := 0
	return func() error {
		calls++
		if calls <= len(errs) {
			return errs[calls-1]
		}
		return nil
	}, &calls
}

func TestRetryReadComesBackAfterARateLimitHonoringRetryAfter(t *testing.T) {
	slept := stubReadRetry(t, noJitter)
	send, calls := answers(rateLimited(time.Second), busy(2*time.Second))
	if err := RetryRead(ctx(t), send); err != nil {
		t.Fatalf("RetryRead = %v, want the third attempt's success", err)
	}
	if *calls != 3 {
		t.Errorf("sent %d times, want 3", *calls)
	}
	if want := []time.Duration{time.Second, 2 * time.Second}; len(*slept) != 2 || (*slept)[0] != want[0] || (*slept)[1] != want[1] {
		t.Errorf("slept %v, want %v (each Retry-After as given)", *slept, want)
	}
}

func TestRetryReadStopsAfterMaxReadAttempts(t *testing.T) {
	stubReadRetry(t, noJitter)
	send, calls := answers(rateLimited(0), rateLimited(0), rateLimited(0), rateLimited(0))
	err := RetryRead(ctx(t), send)
	var prob *ProblemError
	if !errors.As(err, &prob) || !prob.RateLimited() {
		t.Fatalf("RetryRead = %v, want the last 429", err)
	}
	if *calls != MaxReadAttempts {
		t.Errorf("sent %d times, want %d", *calls, MaxReadAttempts)
	}
}

func TestRetryReadBacksOffWhenTheServerNamesNoWait(t *testing.T) {
	slept := stubReadRetry(t, noJitter)
	send, _ := answers(rateLimited(0), rateLimited(0))
	if err := RetryRead(ctx(t), send); err != nil {
		t.Fatalf("RetryRead: %v", err)
	}
	if want := []time.Duration{BaseReadRetryBackoff, 2 * BaseReadRetryBackoff}; len(*slept) != 2 || (*slept)[0] != want[0] || (*slept)[1] != want[1] {
		t.Errorf("slept %v, want %v", *slept, want)
	}
}

func TestRetryReadJitterOnlyLengthensTheWait(t *testing.T) {
	slept := stubReadRetry(t, maxJitter)
	send, _ := answers(rateLimited(time.Second))
	if err := RetryRead(ctx(t), send); err != nil {
		t.Fatalf("RetryRead: %v", err)
	}
	if len(*slept) != 1 || (*slept)[0] < time.Second || (*slept)[0] > time.Second+time.Second/2 {
		t.Errorf("slept %v, want within [1s, 1.5s]", *slept)
	}
	// Half of a long wait would be a long jitter; it is capped.
	*slept = nil
	send, _ = answers(rateLimited(4 * time.Second))
	if err := RetryRead(ctx(t), send); err != nil {
		t.Fatalf("RetryRead: %v", err)
	}
	if want := 4*time.Second + MaxReadRetryJitter; len(*slept) != 1 || (*slept)[0] != want {
		t.Errorf("slept %v, want [%v] (the jitter capped at %v)", *slept, want, MaxReadRetryJitter)
	}
	// The real jitter stays within its bound.
	for i := 0; i < 100; i++ {
		if j := readRetryJitterDefault(time.Second); j < 0 || j >= time.Second {
			t.Fatalf("jitter %v outside [0, 1s)", j)
		}
	}
}

func TestRetryReadGivesUpRatherThanWaitPastTheCap(t *testing.T) {
	slept := stubReadRetry(t, noJitter)
	wait := MaxReadRetryWait/2 + time.Second
	send, calls := answers(rateLimited(wait), rateLimited(wait))
	err := RetryRead(ctx(t), send)
	if err == nil {
		t.Fatal("RetryRead succeeded past the wait cap")
	}
	if *calls != 2 || len(*slept) != 1 {
		t.Errorf("sent %d times after sleeping %v, want 2 sends and one sleep (the second wait would pass %v)", *calls, *slept, MaxReadRetryWait)
	}

	// A single Retry-After past the cap is not waited at all.
	*slept = nil
	send, calls = answers(rateLimited(MaxReadRetryWait + time.Second))
	if err := RetryRead(ctx(t), send); err == nil || *calls != 1 || len(*slept) != 0 {
		t.Errorf("err=%v sends=%d slept=%v, want the 429 at once", err, *calls, *slept)
	}
}

// TestRetryReadDecidesOnBaseWaitsNotJitter: whether a Retry-After is waited
// out depends only on the Retry-After, never on the jitter drawn on top of it.
func TestRetryReadDecidesOnBaseWaitsNotJitter(t *testing.T) {
	for name, jitter := range map[string]func(time.Duration) time.Duration{
		"no jitter": noJitter, "the largest jitter": maxJitter,
	} {
		t.Run(name, func(t *testing.T) {
			slept := stubReadRetry(t, jitter)
			send, calls := answers(rateLimited(8 * time.Second))
			if err := RetryRead(ctx(t), send); err != nil {
				t.Fatalf("RetryRead = %v, want an 8s Retry-After waited out and the retry's success", err)
			}
			if *calls != 2 || len(*slept) != 1 || (*slept)[0] < 8*time.Second || (*slept)[0] > 8*time.Second+MaxReadRetryJitter {
				t.Errorf("sends=%d slept=%v, want 2 sends after one wait in [8s, %v]", *calls, *slept, 8*time.Second+MaxReadRetryJitter)
			}

			// A second 8s would carry the base waits to 16s: not waited.
			*slept = nil
			send, calls = answers(rateLimited(8*time.Second), rateLimited(8*time.Second))
			err := RetryRead(ctx(t), send)
			var prob *ProblemError
			if !errors.As(err, &prob) || !prob.RateLimited() || *calls != 2 || len(*slept) != 1 {
				t.Errorf("err=%v sends=%d slept=%v, want the second 429 after one wait", err, *calls, *slept)
			}
		})
	}
}

// TestRetryReadWaitsOutTwoContentionRetryAfters: a busy server's 503 names a
// 5s Retry-After; two of them fit the budget, whatever the jitter.
func TestRetryReadWaitsOutTwoContentionRetryAfters(t *testing.T) {
	slept := stubReadRetry(t, maxJitter)
	send, calls := answers(busy(5*time.Second), busy(5*time.Second))
	if err := RetryRead(ctx(t), send); err != nil {
		t.Fatalf("RetryRead = %v, want the third attempt's success", err)
	}
	want := 5*time.Second + MaxReadRetryJitter
	if *calls != 3 || len(*slept) != 2 || (*slept)[0] != want || (*slept)[1] != want {
		t.Errorf("sends=%d slept=%v, want 3 sends after two waits of %v", *calls, *slept, want)
	}
}

func TestRetryReadDoesNotRetryOtherAnswers(t *testing.T) {
	stubReadRetry(t, noJitter)
	for name, first := range map[string]error{
		"not found":      &ProblemError{Status: http.StatusNotFound, Code: "not_found"},
		"unauthorized":   &ProblemError{Status: http.StatusUnauthorized, Code: "unauthenticated"},
		"a dial error":   errors.New("connection refused"),
		"an unknown 5xx": &ProblemError{Status: http.StatusInternalServerError, Code: "internal"},
	} {
		send, calls := answers(first)
		if err := RetryRead(ctx(t), send); err != first || *calls != 1 {
			t.Errorf("%s: err=%v sends=%d, want the first answer unretried", name, err, *calls)
		}
	}
}

func TestRetryReadReturnsTheServersAnswerWhenTheCallerGivesUp(t *testing.T) {
	stubReadRetry(t, noJitter)
	c, cancel := context.WithCancel(context.Background())
	cancel()
	limited := rateLimited(time.Second)
	send, calls := answers(limited)
	if err := RetryRead(c, send); err != limited || *calls != 1 {
		t.Errorf("err=%v sends=%d, want the 429 itself, not the context error", err, *calls)
	}
}

func TestHandshakeRetriesARateLimitedContextRead(t *testing.T) {
	slept := stubReadRetry(t, noJitter)
	served := 0
	c, rec := newTestClient(t, Options{}, nil, func(w http.ResponseWriter, r *http.Request) {
		served++
		if served == 1 {
			w.Header().Set("Retry-After", "1")
			problemJSON(w, http.StatusTooManyRequests, `{"status":429,"code":"RATE_LIMITED","title":"Too Many Requests"}`)
			return
		}
		serveContext(contextBody("v0", "proj-1", "issues.list"))(w, r)
	})
	snap, err := c.Handshake(ctx(t))
	if err != nil {
		t.Fatalf("Handshake = %v, want the retried read to succeed", err)
	}
	if !snap.Has("issues.list") || contextReads(rec) != 2 {
		t.Errorf("caps=%v reads=%d, want the second read's snapshot", snap.Capabilities(), contextReads(rec))
	}
	if len(*slept) != 1 || (*slept)[0] != time.Second {
		t.Errorf("slept %v, want the server's 1s Retry-After", *slept)
	}
}

func TestARateLimitIsNotRetryableForWrites(t *testing.T) {
	// Retryable stays the 503 class alone: it is what callers that may resend
	// a write consult, and a 429 is a read-only retry (RetryableRead).
	prob := rateLimited(time.Second).(*ProblemError)
	if prob.Retryable() {
		t.Error("a 429 reports Retryable")
	}
	if _, ok := RetryableRead(prob); !ok {
		t.Error("a 429 is not RetryableRead")
	}
}

// contextReads counts the context reads rec saw.
func contextReads(rec *recorder) int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	n := 0
	for _, r := range rec.reqs {
		if r.method == http.MethodGet && r.path == PathContext {
			n++
		}
	}
	return n
}
