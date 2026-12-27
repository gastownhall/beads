package credhelper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// now is the clock; a variable for tests.
var now = time.Now

// versions remembers the negotiated version per helper executable for the
// life of the process.
var versions = struct {
	mu sync.Mutex
	m  map[string]string
}{m: map[string]string{}}

func negotiated(exe string) string {
	versions.mu.Lock()
	defer versions.mu.Unlock()
	if v, ok := versions.m[exe]; ok {
		return v
	}
	return speaks[0]
}

func setNegotiated(exe, v string) {
	versions.mu.Lock()
	versions.m[exe] = v
	versions.mu.Unlock()
}

// cacheKey is one cached credential: (helper executable, origin, resource,
// config digest).
type cacheKey struct {
	exe, origin, resource, digest string
}

// cacheEntry is one key's state, under cache.mu.
type cacheEntry struct {
	token   Token
	has     bool
	sum     string // SHA-256 of token.Value, hex
	expires time.Time
	// gen is the fence: it moves when a refresh starts and when the entry is
	// invalidated. A run stores its answer
	// only if gen is still what it was when the run started, so a plain get
	// that was in flight across a refresh (or an invalidation) can never put
	// the refused token back over a newer one.
	gen uint64
	// get is the in-flight plain get, joined by other plain gets only.
	get *flight
	// refreshes holds the in-flight refresh call per refused token, so
	// concurrent 401s on one token share one call. Completed calls leave it.
	refreshes map[string]*flight
	// latest is the most recently started in-flight refresh; a plain get
	// that finds the cache empty joins it rather than starting a get that
	// could return the refused token.
	latest *flight
	// refreshedFrom is the refused token hash whose refresh stored the
	// current token, so another 401 on that same token (the helper handed
	// it back) does not run the helper again: at most one refresh call per
	// refused token, with no unbounded memory of past ones.
	refreshedFrom string
}

var cache = struct {
	mu sync.Mutex
	m  map[cacheKey]*cacheEntry
}{m: map[cacheKey]*cacheEntry{}}

// flight is one helper run that callers share. It belongs to no caller: its
// context is the first caller's values without its cancellation, and it is
// canceled (killing the helper's process group) only when every caller
// waiting on it has given up.
type flight struct {
	done      chan struct{}
	tok       Token
	err       error
	cancel    context.CancelFunc
	remaining int // callers still waiting, under cache.mu
	abandoned bool
}

func (e *cacheEntry) valid(at time.Time) bool {
	return e.has && at.Before(e.expires)
}

func entryFor(k cacheKey) *cacheEntry {
	e := cache.m[k]
	if e == nil {
		e = &cacheEntry{refreshes: map[string]*flight{}}
		cache.m[k] = e
	}
	return e
}

func tokenSum(v string) string {
	s := sha256.Sum256([]byte(v))
	return hex.EncodeToString(s[:])
}

// Resolve returns a token for t from the helper cfg names, running
// `get` only when the process cache cannot answer.
//
// After a 401 (t.Refresh with t.RefusedSHA256), it runs a refresh get only
// if the cache still holds the refused token or is empty; at most once per
// refused token, concurrent callers sharing that one call; and never by
// joining an in-flight plain get, which could return the refused token.
func Resolve(ctx context.Context, cfg Config, t Target) (Token, error) {
	exe, err := cfg.Executable()
	if err != nil {
		return Token{}, err
	}
	k := cacheKey{exe: exe, origin: t.Origin, resource: t.Resource, digest: cfg.digest()}
	refresh := t.Refresh && t.RefusedSHA256 != ""

	cache.mu.Lock()
	e := entryFor(k)
	var f *flight
	switch {
	case refresh:
		if e.valid(now()) && (e.sum != t.RefusedSHA256 || e.refreshedFrom == t.RefusedSHA256) {
			// Another request has already refreshed (or this token's one
			// refresh handed the same token back).
			tok := e.token
			cache.mu.Unlock()
			return tok, nil
		}
		if prev := e.refreshes[t.RefusedSHA256]; prev != nil {
			f = prev
			break
		}
		// The refused token is no longer good to anyone.
		if e.sum == t.RefusedSHA256 {
			e.has = false
		}
		e.gen++
		f = start(ctx, e, func(fctx context.Context) (Token, error) {
			return getToken(fctx, cfg, exe, t)
		}, k, t.RefusedSHA256)
		e.refreshes[t.RefusedSHA256] = f
		e.latest = f
	default:
		if e.valid(now()) {
			tok := e.token
			cache.mu.Unlock()
			return tok, nil
		}
		if e.latest != nil {
			// A refresh is minting the replacement; a plain get started now
			// could only return the refused token.
			f = e.latest
			break
		}
		if e.get != nil {
			f = e.get
			break
		}
		plain := t
		plain.Refresh, plain.RefusedSHA256, plain.Challenge = false, "", nil
		f = start(ctx, e, func(fctx context.Context) (Token, error) {
			return getToken(fctx, cfg, exe, plain)
		}, k, "")
		e.get = f
	}
	f.remaining++
	cache.mu.Unlock()

	select {
	case <-f.done:
		return f.tok, f.err
	case <-ctx.Done():
		leave(k, f)
		return Token{}, &Error{Helper: cfg.Name(), Origin: t.Origin, Action: ActionGet, Err: ctx.Err()}
	}
}

// start launches a flight for e under cache.mu. refused is "" for a plain get.
func start(ctx context.Context, e *cacheEntry, run func(context.Context) (Token, error), k cacheKey, refused string) *flight {
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &flight{done: make(chan struct{}), cancel: cancel, err: errors.New("credential helper run did not complete")}
	gen := e.gen
	go func() {
		defer func() {
			if r := recover(); r != nil {
				f.err = errors.New("credential helper run panicked")
			}
			cancel()
			cache.mu.Lock()
			cur := cache.m[k]
			if cur == e {
				e.forget(f)
				// Fenced: only a run that nothing has superseded stores.
				if f.err == nil && !f.abandoned && e.gen == gen {
					e.token, e.has, e.sum = f.tok, true, tokenSum(f.tok.Value)
					e.expires = f.tok.ReuseUntil
					e.refreshedFrom = refused
				}
			}
			cache.mu.Unlock()
			close(f.done)
		}()
		f.tok, f.err = run(fctx)
		if f.err == nil {
			// Every caller of this run, stored or fenced, learns how long
			// the token may be reused.
			f.tok.ReuseUntil = cacheUntil(f.tok, now())
		}
	}()
	return f
}

// forget drops every in-flight reference to f, under cache.mu.
func (e *cacheEntry) forget(f *flight) {
	if e.get == f {
		e.get = nil
	}
	if e.latest == f {
		e.latest = nil
	}
	for sum, rf := range e.refreshes {
		if rf == f {
			delete(e.refreshes, sum)
		}
	}
}

// leave records that a caller gave up waiting on f; the last one abandons
// the run, which kills the helper's process group.
func leave(k cacheKey, f *flight) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	f.remaining--
	if f.remaining > 0 {
		return
	}
	select {
	case <-f.done:
		return
	default:
	}
	f.abandoned = true
	if e := cache.m[k]; e != nil {
		e.forget(f)
	}
	f.cancel()
}

// cacheUntil is when a token stops being served from the cache: its expiry
// minus 10 s, or 60 s from now without one.
func cacheUntil(tok Token, at time.Time) time.Time {
	if tok.Expires.IsZero() {
		return at.Add(defaultTokenLifetime)
	}
	return tok.Expires.Add(-expirySkew)
}

func getToken(ctx context.Context, cfg Config, exe string, t Target) (Token, error) {
	resp, err := call(ctx, cfg, exe, t, ActionGet, now)
	if err != nil {
		return Token{}, err
	}
	return Token{Value: resp.token, Expires: resp.expiry, Provider: resp.provider, Subject: resp.subject}, nil
}

// Holds reports whether any helper's cached token in this process is
// refused, so a 401 on another rung's token need not read the credentials
// file (InvalidateIf would drop nothing).
func Holds(refused string) bool {
	if refused == "" {
		return false
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for _, e := range cache.m {
		if e.has && e.token.Value == refused {
			return true
		}
	}
	return false
}

// InvalidateIf drops the cached token for t if it is still refused.
func InvalidateIf(cfg Config, t Target, refused string) {
	exe, err := cfg.Executable()
	if err != nil {
		return
	}
	k := cacheKey{exe: exe, origin: t.Origin, resource: t.Resource, digest: cfg.digest()}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	e := cache.m[k]
	if e == nil || !e.has || e.token.Value != refused {
		return
	}
	if e.refreshedFrom == tokenSum(refused) {
		// This token is what the one refresh for it handed back: dropping
		// it would make every later 401 on it run the helper again.
		return
	}
	e.has = false
	e.gen++
}

// CacheState is what Describe knows about the cached token, never the token.
type CacheState struct {
	// State is "hit", "expired" or "miss".
	State   string
	Expires time.Time // the token's own expiry, when known
	Subject string
}

// Describe reports the cache state for t without running anything.
func Describe(cfg Config, exe string, t Target) CacheState {
	k := cacheKey{exe: exe, origin: t.Origin, resource: t.Resource, digest: cfg.digest()}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	e := cache.m[k]
	switch {
	case e == nil || !e.has:
		return CacheState{State: "miss"}
	case e.valid(now()):
		return CacheState{State: "hit", Expires: e.token.Expires, Subject: e.token.Subject}
	default:
		return CacheState{State: "expired", Expires: e.token.Expires, Subject: e.token.Subject}
	}
}

// Login runs the helper's login action in the foreground: stdin and stderr
// are the user's terminal, stdout is captured for the Status, and there is
// no timeout. It drops any cached token for t first, so the next get asks
// the helper again. For bd auth login.
func Login(ctx context.Context, cfg Config, t Target) (Session, error) {
	return session(ctx, cfg, t, ActionLogin)
}

// Logout runs the helper's logout action (stdin the null device, 30 s
// limit) and drops any cached token for t. For bd auth logout.
func Logout(ctx context.Context, cfg Config, t Target) (Session, error) {
	return session(ctx, cfg, t, ActionLogout)
}

func session(ctx context.Context, cfg Config, t Target, action string) (Session, error) {
	exe, err := cfg.Executable()
	if err != nil {
		return Session{}, err
	}
	dropCached(cacheKey{exe: exe, origin: t.Origin, resource: t.Resource, digest: cfg.digest()})
	t.Refresh, t.RefusedSHA256, t.Challenge = false, "", nil
	resp, err := call(ctx, cfg, exe, t, action, now)
	if err != nil {
		return Session{}, err
	}
	return Session{Provider: resp.provider, Subject: resp.subject, Expires: resp.expiry}, nil
}

func dropCached(k cacheKey) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if e := cache.m[k]; e != nil {
		e.has = false
		e.gen++
	}
}
