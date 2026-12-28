package wire

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"
)

// The bounded retry of a read the server turned away for now.
//
// Two answers say "come back": the 503 class (Retryable — a busy or
// unavailable server) and a 429 (RateLimited — a server or a gateway in front
// of it that is metering the caller). A read is safe to send again after
// either, because a read applies nothing; a write is not, because the v0 wire
// carries no idempotency key a server could deduplicate a resend by, and a
// 503 can interrupt a write whose first attempt already committed. So only a
// Replayable request is ever retried here, and the context read the handshake
// makes is one.
//
// Every bd process in a busy city is short-lived and many run at once, so the
// retry is shaped to be cheap for the server rather than fast for one caller:
// it honors the server's Retry-After, adds a small jitter on top so a burst of
// processes turned away together does not come back together, stops after
// MaxReadAttempts, and gives up early rather than let the waits the server
// asked for add up past MaxReadRetryWait — a command that would rather fail
// than stall is still told the server's answer.
//
// Whether to retry is decided on the base waits alone (the Retry-After, or the
// computed backoff), never on the jitter, so the same answers from the server
// always get the same number of retries. The jitter sits outside that budget
// and is capped at MaxReadRetryJitter per wait, so one read sleeps at most
// MaxReadRetryWait plus that cap for each retry.
const (
	// MaxReadAttempts bounds how many times one read is sent: the first
	// attempt and two retries.
	MaxReadAttempts = 3
	// MaxReadRetryWait bounds the sum of the base waits (each Retry-After, or
	// the computed backoff) one read sleeps between its attempts. A
	// Retry-After that would carry the sum past it ends the retries instead of
	// being shortened: coming back before the server said to only earns the
	// same answer again. Two 5s Retry-Afters fit; one past 10s is not waited.
	MaxReadRetryWait = 10 * time.Second
	// MaxReadRetryJitter caps the jitter added on top of one base wait. It is
	// outside MaxReadRetryWait, so it never decides whether a retry happens.
	MaxReadRetryJitter = time.Second
	// BaseReadRetryBackoff is the wait before the first retry when the server
	// named no Retry-After. It doubles each retry, capped at
	// MaxReadRetryBackoff.
	BaseReadRetryBackoff = 200 * time.Millisecond
	// MaxReadRetryBackoff caps a COMPUTED backoff. A server's own Retry-After
	// is already bounded by Options.MaxRetryAfter and is honored as given.
	MaxReadRetryBackoff = 5 * time.Second
)

// RateLimited reports whether the server (or a gateway in front of it) said
// the caller is over its request budget: a 429, whatever its code. A
// rate-limited request was refused before it was served, and its Retry-After
// names when the budget refills.
func (e *ProblemError) RateLimited() bool {
	return e.Status == http.StatusTooManyRequests
}

// RetryableRead reports whether err is an answer a replayable request may
// come back to — Retryable or RateLimited — and returns the problem that says
// so.
func RetryableRead(err error) (*ProblemError, bool) {
	var prob *ProblemError
	if !errors.As(err, &prob) {
		return nil, false
	}
	return prob, prob.Retryable() || prob.RateLimited()
}

// readRetryJitterDefault returns a random duration in [0, n).
func readRetryJitterDefault(n time.Duration) time.Duration {
	if n <= 0 {
		return 0
	}
	return rand.N(n) //nolint:gosec // G404: jitter for retry backoff does not need crypto rand
}

// readRetryJitter is readRetryJitterDefault, as a variable so a test can make
// the schedule deterministic.
var readRetryJitter = readRetryJitterDefault

// readRetryBase is the wait before retry number attempt (0 for the first
// retry) after prob, before jitter: the server's Retry-After when it named
// one, else an exponential backoff from BaseReadRetryBackoff capped at
// MaxReadRetryBackoff. It is what counts against MaxReadRetryWait.
func readRetryBase(prob *ProblemError, attempt int) time.Duration {
	if prob.RetryAfter > 0 {
		return prob.RetryAfter
	}
	wait := BaseReadRetryBackoff << attempt
	if wait > MaxReadRetryBackoff || wait <= 0 {
		wait = MaxReadRetryBackoff
	}
	return wait
}

// ReadRetryWait is how long to sleep before retry number attempt after prob:
// the base wait plus up to half of it again as jitter, the jitter capped at
// MaxReadRetryJitter. The jitter only ever lengthens the wait, so a
// Retry-After is never undercut.
func ReadRetryWait(prob *ProblemError, attempt int) time.Duration {
	base := readRetryBase(prob, attempt)
	return base + min(readRetryJitter(base/2+1), MaxReadRetryJitter)
}

// readRetrySleep waits for d or until ctx is done. It is a variable so a test
// can observe the schedule without sleeping through it.
var readRetrySleep = func(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// RetryRead runs send, a replayable read, until it succeeds, answers anything
// other than a RetryableRead problem, or the attempt and wait budgets above
// are spent. The wait budget counts base waits only, so whether a retry
// happens does not depend on the jitter. It returns send's last error, never a context error of its own:
// when the caller's deadline wins mid-wait the server's answer is the
// actionable diagnosis, and the deadline is downstream of it.
//
// The caller decides what is replayable; RetryRead does not look at the
// request. Wrapping a write in it would resend that write.
func RetryRead(ctx context.Context, send func() error) error {
	return retryBounded(ctx, send, RetryableRead)
}

// retryBounded is the one bounded retry loop: it sends again while retryable
// says the answer is one to come back to, within the attempt and wait budgets
// above. RetryRead and RetryNotForwarded differ only in retryable.
func retryBounded(ctx context.Context, send func() error, retryable func(error) (*ProblemError, bool)) error {
	err := send()
	var sleptBase time.Duration
	for attempt := 0; attempt < MaxReadAttempts-1; attempt++ {
		prob, retry := retryable(err)
		if !retry {
			return err
		}
		base := readRetryBase(prob, attempt)
		if sleptBase+base > MaxReadRetryWait {
			return err
		}
		sleptBase += base
		if readRetrySleep(ctx, ReadRetryWait(prob, attempt)) != nil {
			return err
		}
		err = send()
	}
	return err
}
