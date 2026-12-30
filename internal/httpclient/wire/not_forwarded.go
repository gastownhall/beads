package wire

import (
	"context"
	"errors"
	"net/http"
)

// The hosted gateway's refusal of a request it never sent on.
//
// A hosted gateway in front of an HTTP store (Beads Cloud's /v0 gateway) turns
// a request away with a 503 when its admission finds no free slot for it
// within a short bounded wait: the caller's share, the project's in-flight
// cap, or the gateway's own. That refusal is made before the request is sent
// to the project's service, on any attempt, so nothing was performed. The
// gateway says so on its `unavailable` code with `reason` `not_forwarded`, and
// names a Retry-After (2s today, never above 5s). The gateway marks nothing
// else this way: an answer the service gave is re-minted, never relayed, so
// the marker cannot come from upstream, and a write that may have been
// delivered is the gateway's 502 `outcome_unknown` instead.
//
// It is the one answer to a WRITE that says the write was not delivered, so it
// is the one a write is sent again after (RetryNotForwarded). Every other
// refusal of a write, the same 503 without the reason included, makes no such
// claim: a 503 can interrupt a write whose first attempt already committed,
// and the v0 wire carries no idempotency key a server could deduplicate a
// resend by.
const (
	// CodeGatewayUnavailable is the hosted gateway's 503 code. It is not bd
	// serve's (busy, db_unavailable and events_watch_saturated are), so it is
	// not in the code table: it takes the 503 default branch, ErrBusy.
	CodeGatewayUnavailable = "unavailable"
	// ReasonNotForwarded is the `reason` the hosted gateway sets on a
	// CodeGatewayUnavailable 503 it answered without sending the request on.
	ReasonNotForwarded = "not_forwarded"
)

// NotForwarded reports whether the answer is the hosted gateway's refusal of
// a request it never sent on: a 503 whose code is CodeGatewayUnavailable and
// whose reason is ReasonNotForwarded. All three must hold. The marker on any
// other status or code is not this contract.
func (e *ProblemError) NotForwarded() bool {
	return e.Status == http.StatusServiceUnavailable &&
		e.Code == CodeGatewayUnavailable &&
		e.Reason == ReasonNotForwarded
}

// NotForwardedRefusal reports whether err is a NotForwarded answer, and
// returns the problem that says so.
func NotForwardedRefusal(err error) (*ProblemError, bool) {
	var prob *ProblemError
	if !errors.As(err, &prob) {
		return nil, false
	}
	return prob, prob.NotForwarded()
}

// RetryNotForwarded runs send, a request that is NOT replayable (a write),
// and sends it again only after a NotForwarded refusal: nothing reached the
// server, so the resend is the request's first delivery. It is RetryRead's
// schedule, with that one answer in place of RetryRead's 503s and 429s: at
// most MaxReadAttempts sends, each wait the gateway's Retry-After (or the
// computed backoff when it named none) plus jitter, and no wait that would
// carry the base waits past MaxReadRetryWait. Every other answer, an error
// that is not a problem included, is returned at once, even after a resend.
// It returns send's last error, never a context error of its own.
func RetryNotForwarded(ctx context.Context, send func() error) error {
	return retryBounded(ctx, send, NotForwardedRefusal)
}
