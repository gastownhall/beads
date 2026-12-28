// Contributed by gascity from bd-enterprise (internal/enterprise/httpstore/dispatch.go@49d1df2f6)
// to OSS beads under the MIT license.
package httpclient

import (
	"context"
	"fmt"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// maxIdempotentRetries bounds how many times dispatch comes back to a busy or
// rate-limiting server for one replayable request: wire.RetryRead's attempts,
// less the first. A client that hammered past it would BE the contention it is
// waiting out.
const maxIdempotentRetries = wire.MaxReadAttempts - 1

// dispatch is this store's ONE door to the wire, and the only place the
// two-speed policy of D6 is spelled.
//
// Every operation goes through Preflight first — the policy itself lives in the
// wire package, which knows that five baseline operations return immediately and
// that every other one forces the handshake and consults the advertised token.
// Putting the call here rather than at each role method is what makes "every
// dispatch site honors the two-speed policy" a property of the code rather than
// of a reviewer's memory: a role that wants to reach the server has no other
// route to it.
//
// The bounded retry lives here too (wire.RetryRead): a 503-class busy answer
// or a 429 rate limit is come back to, honoring the server's Retry-After plus
// jitter, within a cap on attempts and on total wait. Whether either is safe
// to come back to is the question wire.Request.Replayable answers: yes for a
// read, and for the one write marked Idempotent, the lease heartbeat, whose
// replay moves the expiry and applies nothing twice. (The wire does resend a
// replayable request once, at once, when its first attempt stalled before any
// headers or had its connection reset; that retry answers a transport-level
// failure, a 503 or 429 is the server's answer.)
//
// A store with no transport is a build-wiring fault (ErrNoTransport), not the
// user's: the workspace and the server may both be fine.
func (s *Store) dispatch(ctx context.Context, req wire.Request, out any) error {
	if s.wire == nil {
		return fmt.Errorf("%w: cannot dial %s", ErrNoTransport, s.target)
	}
	// Before the preflight, so the tripwire costs no handshake: `limit=0` is
	// refused off loopback, and this client never sends it (unlimited_read.go).
	if err := refuseUnlimitedOnWire(req); err != nil {
		return err
	}
	if err := s.wire.Preflight(ctx, req.Op); err != nil {
		return err
	}

	send := func() error { return s.wire.Do(ctx, req, out) }
	// Only a replayable request is retried: a GET, a read on POST that says so
	// (the batch get), or the heartbeat, the one write that says so (see
	// httpHeartbeater). A 503 can interrupt a non-idempotent write whose first
	// attempt already committed before the server ran out of slots, so
	// resending a POST/PATCH/DELETE could double-apply it — DELETE included,
	// since forgetMemory is a mutation the wire happens to spell as one. The v0
	// wire carries no idempotency key a server could deduplicate a resend by,
	// so a write turned away by a 429 is not resent either.
	//
	// The one answer a write IS sent again after is the hosted gateway's
	// refusal of a request it never sent on (wire.ProblemError.NotForwarded):
	// nothing reached the server, so the resend is the write's first
	// delivery. The wire client's Do makes that resend itself, for every
	// write it sends, so it is not repeated here.
	if !req.Replayable() {
		return send()
	}
	return wire.RetryRead(ctx, send)
}
