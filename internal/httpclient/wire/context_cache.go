package wire

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
)

// The handshake's cross-process half.
//
// Handshake reads the context once per Client, which holds it to one read
// per process. A city that drives a hosted store spawns many short bd
// processes a second, though, and each one paid that read before its real
// request: against a rate-limited front door the context read alone was a
// large share of the budget. A ContextCache lets a process that starts
// shortly after another take the body that one read instead of asking again.
//
// What may be served from it is bounded by what the body is for:
//
//   - The gates are never skipped. A cached body is put through the same
//     api_version, wire-revision and project-identity checks a fetched one is,
//     and a cached body that FAILS one is not reported: it is dropped and the
//     server is asked, so a refusal is always the server's current answer.
//   - A capability the cached body does not advertise is not refused from it.
//     Preflight and ApplyBatch's batch limit ask the server again first
//     (LiveHandshake), and so does every store-side refusal, so a server that
//     gained a capability since is never refused for lacking it. So does a
//     store about to leave off a member that a server with the capability
//     would read differently (a template stand-down, an unprotected sweep's
//     explicit protect_live_dependents: false).
//   - A capability whose absence an older server does not refuse — one that
//     changes what an accepted request does rather than whether it is accepted
//     — is never acted on from a cached body either. The store re-reads the
//     server before it relies on one (httpclient's silentCapabilities), or,
//     for the template guard, sends the member an older server refuses
//     (UpdateFlags.AllowTemplateExplicit).
//   - A caller that needs the server's present answer rather than a recent
//     one — the external-dependency policy probe a claim or close makes, and
//     the liveness ping — asks LiveHandshake, which never answers from the
//     cache.
//   - An answer that says the server has changed under the cached body
//     (contextChangeSignal) drops the entry, so the NEXT process asks.
//
// The staleness that remains, within the TTL, is of two kinds:
//
//   - A server that DROPPED a capability (a downgrade or a re-composition) is
//     sent a request that names a member or route the capability gates. The
//     server refuses it (unknown_parameter, or a 404 on a route the store
//     then confirms live and reports as the missing capability); the command
//     fails visibly and the entry is dropped.
//   - A capability whose absence only selects an older, still-working route
//     or encoding is answered from the cached body: batch get, batch close,
//     claim-next and a claim-only update take their composed fallbacks, a
//     sorted list sorts client-side, `bd update --status closed` omits the
//     closing session (and says so on stderr), and `bd set-state` names the
//     exact labels it read rather than the dimension prefix (the pre-prefix
//     shape, with its concurrent-writer race). Against a server that gained
//     the capability since, the result is the one an older server would
//     give: never a refusal, and never a request the server reads
//     differently from what the client meant.
type ContextCache interface {
	// Load returns the cached body for identity while it is fresh.
	Load(identity string) (apigen.ContextResponse, bool)
	// Store records a body this process fetched and gated. Best effort.
	Store(identity string, body apigen.ContextResponse)
	// Invalidate drops the entry for identity. Best effort.
	Invalidate(identity string)
}

// CredentialIdentifier is the optional CredentialProvider half the context
// cache keys on. CredentialIdentity names the principal the provider
// authorizes as, in a form that is safe to persist and stable for as long as
// the credential is: a digest of a bearer token, never the token. A different
// credential must yield a different identity, because the server's context
// can differ by caller.
//
// The client asks for it once per handshake, with the handshake lock held,
// immediately before it would load the cache or read the server, and records
// the answer; every later invalidation uses the recorded identity and never
// calls the provider, so an error path never waits on it. After a SUCCESSFUL
// live read it asks once more, and does not store a body read across a
// change of identity (a 401 refresh, or a rotation between retries).
// Implementations must be cheap and must not block: answer from the
// credential already resolved, or resolve it exactly as the Authorize that
// follows would (at most the work that Authorize would do anyway), and make
// no network round trip of their own.
//
// A provider that does not implement it gets no cross-process cache: there is
// no way to tell two of its processes are the same caller.
type CredentialIdentifier interface {
	CredentialIdentity(ctx context.Context) (string, error)
}

// AnonymousCredentialIdentity is the identity of a client dialed with no
// credential at all (the loopback-trust posture).
const AnonymousCredentialIdentity = "anonymous"

type contextCacheSlot struct {
	mu    sync.Mutex
	cache ContextCache
	// identity is the credential identity the last handshake resolved, and so
	// the key the snapshot in hand was loaded or stored under. "" until a
	// handshake has resolved one.
	identity string
}

// UseContextCache attaches cache to the handshake. The first attach wins: a
// transport shared by several opens of the same workspace is attached once
// per open, with the same cache.
func (c *Client) UseContextCache(cache ContextCache) {
	if cache == nil {
		return
	}
	c.ctxCache.mu.Lock()
	defer c.ctxCache.mu.Unlock()
	if c.ctxCache.cache == nil {
		c.ctxCache.cache = cache
	}
}

// contextCacheKey is the cache a handshake uses and the identity it keys it
// by, resolved once per handshake.
type contextCacheKey struct {
	cache    ContextCache
	identity string
}

// resolveContextCacheKey asks the credential provider for its identity — the
// one call per handshake (CredentialIdentifier) — and records it for the
// stores and invalidations that follow. It returns nil when there is no
// cache or no stable identity for this client's credential. The caller holds
// handshake.mu.
func (c *Client) resolveContextCacheKey(ctx context.Context) *contextCacheKey {
	c.ctxCache.mu.Lock()
	cache := c.ctxCache.cache
	c.ctxCache.mu.Unlock()
	if cache == nil {
		return nil
	}
	identity := AnonymousCredentialIdentity
	if c.creds != nil {
		ider, isIder := c.creds.(CredentialIdentifier)
		if !isIder {
			return nil
		}
		id, err := ider.CredentialIdentity(ctx)
		if err != nil || id == "" {
			return nil
		}
		identity = id
	}
	c.ctxCache.mu.Lock()
	c.ctxCache.identity = identity
	c.ctxCache.mu.Unlock()
	return &contextCacheKey{cache: cache, identity: identity}
}

// credentialUnchanged reports whether the credential identity is still the
// one key was resolved under, after a successful live read. When it moved
// during the read (a 401 refresh, or a rotation between retries), the body
// is not attributable to either identity, so the caller does not store it;
// the new identity is recorded so later invalidations target the credential
// the process now holds. It is asked only on this success path, never on an
// error path.
func (c *Client) credentialUnchanged(ctx context.Context, key *contextCacheKey) bool {
	if c.creds == nil {
		return true
	}
	ider, ok := c.creds.(CredentialIdentifier)
	if !ok {
		return false
	}
	id, err := ider.CredentialIdentity(ctx)
	if err != nil || id == "" {
		return false
	}
	if id == key.identity {
		return true
	}
	c.ctxCache.mu.Lock()
	c.ctxCache.identity = id
	c.ctxCache.mu.Unlock()
	return false
}

// recordedContextCacheKey is the key the last handshake resolved, or nil. It
// never calls the credential provider, so it is safe on any error path.
func (c *Client) recordedContextCacheKey() *contextCacheKey {
	c.ctxCache.mu.Lock()
	defer c.ctxCache.mu.Unlock()
	if c.ctxCache.cache == nil || c.ctxCache.identity == "" {
		return nil
	}
	return &contextCacheKey{cache: c.ctxCache.cache, identity: c.ctxCache.identity}
}

// loadCachedHandshake returns a gated snapshot built from the cache, or nil.
// A cached body that fails a gate is dropped rather than reported.
func (c *Client) loadCachedHandshake(key *contextCacheKey) *Snapshot {
	if key == nil {
		return nil
	}
	body, ok := key.cache.Load(key.identity)
	if !ok {
		return nil
	}
	snap, err := c.gate(body)
	if err != nil {
		key.cache.Invalidate(key.identity)
		return nil
	}
	snap.cached = true
	return snap
}

// invalidateRecordedContextCache drops the entry under the identity the last
// handshake recorded. A client that has not handshaken has nothing recorded
// and drops nothing: it never asks the provider from here.
func (c *Client) invalidateRecordedContextCache() {
	if key := c.recordedContextCacheKey(); key != nil {
		key.cache.Invalidate(key.identity)
	}
}

// InvalidateContextCache drops this client's cross-process context entry, if
// the snapshot it holds came from one. A store that refused an operation for a
// capability the snapshot lacks calls it, so the next process asks the server
// rather than refusing from the same copy. It reports whether it dropped one.
// It dials nothing and never calls the credential provider: the entry is the
// one recorded when the snapshot was loaded.
func (c *Client) InvalidateContextCache() bool {
	c.handshake.mu.Lock()
	cached := c.handshake.snap != nil && c.handshake.snap.cached
	c.handshake.mu.Unlock()
	if !cached {
		return false
	}
	c.invalidateRecordedContextCache()
	return true
}

// contextChangeSignal reports whether err is an answer that says the server
// is no longer the one a cached context describes:
//
//   - project_mismatch: the URL now serves another project;
//   - wire_revision_unsupported: the server's wire range moved;
//   - unknown_parameter: a parameter sent on the strength of an advertised
//     capability is one the server does not know;
//   - a 404 or 501 that is not a bd problem at all (no code): a route a front
//     door in front of the server no longer has.
//
// A coded 404 is NOT one here. bd serve answers a path it has no route for
// with the same coded not_found it uses for a missing entity, so this layer
// cannot tell a withdrawn route from a missing row. The store, which knows
// which routes it chose on the strength of a capability, re-reads the server
// on a 404 from one of those while its snapshot is borrowed
// (httpclient's confirmRouteServed), and that live read replaces the entry.
func contextChangeSignal(err error) bool {
	var prob *ProblemError
	if !errors.As(err, &prob) {
		return false
	}
	switch prob.Reason {
	case ReasonProjectMismatch, ReasonWireRevisionUnsupported, ReasonUnknownParameter:
		return true
	}
	switch prob.Status {
	case http.StatusNotFound, http.StatusNotImplemented:
		return prob.Code == ""
	}
	return false
}

// ReasonUnknownParameter is the Problem `reason` the server sets when a
// request carries a parameter it does not recognize. It mirrors
// httpapi.ReasonUnknownParameter.
const ReasonUnknownParameter = "unknown_parameter"
