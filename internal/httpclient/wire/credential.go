// Contributed by gascity from bd-enterprise (internal/enterprise/httpstore/wire/credential.go@49d1df2f6)
// to OSS beads under the MIT license.
package wire

import (
	"context"
	"net/http"
)

// CredentialProvider authorizes outbound requests.
//
// Implementations must be safe for concurrent use, must never log or persist a
// secret, and must FAIL CLOSED: a configured source that errors aborts the
// request rather than silently downgrading to a lower rung of the ladder. That
// is the postgres credential ladder's rule
// (internal/storage/postgres/credential.go), and it is the difference between a
// misconfigured token file and an unauthenticated request nobody noticed.
//
// The interface is declared here rather than in the store package the
// original (bd-enterprise-internal) design sketched it in, because this is
// the only layer that consumes it; the store package aliases it, so there is
// still one type.
type CredentialProvider interface {
	// Authorize adds credentials to req (Authorization: Bearer, DPoP, ...).
	// A no-auth deployment — the loopback-trust OSS server, which has no token
	// file at all — returns nil without modifying req.
	//
	// It is called once per request the client builds, not once per attempt:
	// a replayable request whose first attempt stalls or has its connection
	// reset is resent once with the headers Authorize set, up to the client's
	// overall timeout later (see Client.roundTrip). A provider whose
	// credentials are single-use or expire within that window should expect
	// the resend to draw a 401, which reaches Refresh like any other.
	//
	// The error must not carry the credential: it travels into the client's own
	// error text, which reaches logs and terminals.
	Authorize(ctx context.Context, req *http.Request) error

	// Refresh is consulted after exactly one 401 on an authorized request.
	// Returning retry=true re-issues that request once, through Authorize
	// again; returning retry=false surfaces the 401 as it stands.
	//
	// This is the client half of the server's token-rotation contract
	// (internal/httpapi/auth.go: the token file is re-read on a ~1s gate, so
	// rotation is write {new,old}, roll the clients, drop old). A client that
	// rolled mid-flight 401s once and succeeds on the retry. One retry is the
	// whole window: a second 401 is a credential this server does not accept,
	// and retrying it again would only turn a clear refusal into a loop.
	Refresh(ctx context.Context) (retry bool, err error)
}

// CredentialError is a request this client did not send, or did not re-send
// after a 401, because its CredentialProvider failed: a token command that
// exited non-zero, a malformed credential setting. Its text is the wrapped
// error's, unchanged. It is typed so a caller can tell a failure of the
// credential, which every later request would share, from an answer about one
// request; it is neither a ProblemError (the server said nothing about it) nor
// a ConnectError.
type CredentialError struct {
	Err error
}

func (e *CredentialError) Error() string { return e.Err.Error() }

func (e *CredentialError) Unwrap() error { return e.Err }

// RefreshInfo is what the client knows about a 401 when it asks the provider
// to refresh.
type RefreshInfo struct {
	// Challenge is the server's WWW-Authenticate challenge (the Bearer one when
	// it offered several). It is nil when the 401 carried no challenge, or none
	// that parsed. Its values are server-controlled hints, never configuration.
	Challenge *Challenge
	// Refused is the exact Authorization header value the refused attempt
	// carried, "" if it carried none. A provider compares it with what it would
	// send next: by the time it is asked, another request may already have
	// refreshed, so its own current credential is not necessarily the one the
	// server refused.
	Refused string
}

// ChallengeRefresher is the optional, preferred half of a CredentialProvider:
// when a provider implements it, a 401 calls RefreshChallenge instead of
// Refresh. Its contract is Refresh's: retry=true re-issues the request once
// through Authorize, an error fails closed, and the error must not carry the
// credential.
type ChallengeRefresher interface {
	RefreshChallenge(ctx context.Context, info RefreshInfo) (retry bool, err error)
}

// RetryRefresher binds the refreshed credential to this retry alone.
// A short-lived credential may already be outside the normal cache window.
type RetryRefresher interface {
	RefreshForRetry(context.Context, RefreshInfo) (context.Context, bool, error)
}

func (c *Client) refreshAfter401(ctx context.Context, challenge *Challenge, refused string) (context.Context, bool, error) {
	info := RefreshInfo{Challenge: challenge, Refused: refused}
	if rr, ok := c.creds.(RetryRefresher); ok {
		return rr.RefreshForRetry(ctx, info)
	}
	if cr, ok := c.creds.(ChallengeRefresher); ok {
		retry, err := cr.RefreshChallenge(ctx, info)
		return ctx, retry, err
	}
	retry, err := c.creds.Refresh(ctx)
	return ctx, retry, err
}

// annotate401 attaches the client-side facts to a final 401: the rung the
// refused credential came from, or that no credential is configured.
func (c *Client) annotate401(prob *ProblemError, sentAuth string) {
	prob.CredentialSource = credentialSource(c.creds)
	prob.NoCredential = noCredential(c.creds, sentAuth)
	if h, ok := c.creds.(unauthenticatedHinter); ok {
		prob.Hint = stripControlRunes(h.UnauthenticatedHint())
	}
}

// noCredential reports whether a refused request can be said to have had no
// credential configured: it carried no Authorization header, and there is no
// provider, or the provider reports where its credential comes from
// (credentialSourceReporter) and names nothing. A provider that cannot say is
// never claimed to have none: a CredentialProvider may authorize a request
// with a header of its own.
func noCredential(cp CredentialProvider, sentAuth string) bool {
	if sentAuth != "" {
		return false
	}
	if cp == nil {
		return true
	}
	r, ok := cp.(credentialSourceReporter)
	return ok && r.Source() == ""
}

// unauthenticatedHinter is the optional half of a CredentialProvider that
// knows how its credential is configured, and so what an operator should
// check after a final 401. The default bearer ladder returns
// UnauthenticatedHint; a provider an embedder or a gateway build supplies
// gives no hint, so a 401 never points its user at settings it does not read.
type unauthenticatedHinter interface {
	UnauthenticatedHint() string
}

// RejectionObserver forgets only the exact credential a server refused.
// Unlike refresh, this also runs for a final 401 and must never replay or mint.
// ctx is the refused request's: forgetting may wait on another process's lock.
type RejectionObserver interface {
	Rejected(ctx context.Context, header string)
}

func (c *Client) observeRejection(resp *http.Response, req *http.Request) {
	if resp.StatusCode == http.StatusUnauthorized {
		if observer, ok := c.creds.(RejectionObserver); ok {
			observer.Rejected(req.Context(), req.Header.Get("Authorization"))
		}
	}
}
