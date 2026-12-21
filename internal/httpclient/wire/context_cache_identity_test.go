package wire

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
)

// rotatingIdentity is a provider whose identity can change under the client,
// as a rotated token's does, and that counts how often it was asked.
type rotatingIdentity struct {
	staticToken
	mu       sync.Mutex
	identity string
	asked    int
}

func (r *rotatingIdentity) CredentialIdentity(context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked++
	return r.identity, nil
}

func (r *rotatingIdentity) rotate(identity string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.identity = identity
}

func TestTheCredentialIdentityIsResolvedOncePerHandshakeAndRecorded(t *testing.T) {
	cache := newMemContextCache()
	cache.put(t, "id-1", contextBody("v0", "proj-1", "issues.get"))
	creds := &rotatingIdentity{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	c, _ := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == PathContext {
			_, _ = io.WriteString(w, contextBody("v0", "proj-1", "issues.get"))
			return
		}
		problemJSON(w, http.StatusBadRequest, `{"status":400,"code":"invalid_argument","reason":"unknown_parameter","param":"x"}`)
	})
	c.UseContextCache(cache)
	if snap, err := c.Handshake(ctx(t)); err != nil || !snap.Cached() {
		t.Fatalf("Handshake: cached=%v err=%v", snap != nil && snap.Cached(), err)
	}
	if creds.asked != 1 {
		t.Fatalf("provider asked %d times by one handshake, want 1", creds.asked)
	}

	// The token rotates; the change signal and a store refusal both drop the
	// entry the handshake borrowed, without asking the provider again.
	creds.rotate("id-2")
	_ = c.Do(ctx(t), Request{Op: OpGetIssue, Method: http.MethodGet, Path: "/v0/beads/issues/bd-1"}, nil)
	if cache.has("id-1") || len(cache.invalidated) != 1 || cache.invalidated[0] != "id-1" {
		t.Errorf("invalidated = %v, want the recorded id-1 dropped", cache.invalidated)
	}
	if creds.asked != 1 {
		t.Errorf("provider asked %d times, want still 1", creds.asked)
	}

	// A live re-read resolves (and records) the identity afresh before the
	// read, and asks once more after it to check the credential did not move
	// underneath it.
	if _, err := c.LiveHandshake(ctx(t)); err != nil {
		t.Fatalf("LiveHandshake: %v", err)
	}
	if creds.asked != 3 || !cache.has("id-2") {
		t.Errorf("asked=%d stored under id-2=%v, want two more asks and the live body stored under id-2", creds.asked, cache.has("id-2"))
	}
}

func TestAFailedLiveReReadDropsTheBorrowedSnapshot(t *testing.T) {
	cache := newMemContextCache()
	cache.put(t, "id-1", contextBody("v0", "proj-1", "issues.get"))
	creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	var failing atomic.Bool
	c, _ := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			problemJSON(w, http.StatusServiceUnavailable, `{"status":503,"code":"unavailable"}`)
			return
		}
		_, _ = io.WriteString(w, contextBody("v0", "proj-1", "issues.get"))
	})
	c.UseContextCache(cache)
	if snap, err := c.Handshake(ctx(t)); err != nil || !snap.Cached() {
		t.Fatalf("Handshake: cached=%v err=%v", snap != nil && snap.Cached(), err)
	}
	failing.Store(true)
	if _, err := c.LiveHandshake(ctx(t)); err == nil {
		t.Fatal("LiveHandshake succeeded against a failing server")
	}
	if held := c.HeldHandshake(); held != nil {
		t.Errorf("the borrowed snapshot survived a failed live re-read: %+v", held)
	}
}

func TestApplyBatchConfirmsABorrowedAbsenceOfTheLargeCeiling(t *testing.T) {
	cache := newMemContextCache()
	cache.put(t, "id-1", contextBody("v0", "proj-1", withBatchApply()...))
	creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	c, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds,
		serveEverything(contextBody("v0", "proj-1", withBatchApply(CapBatchApplyLarge)...)))
	c.UseContextCache(cache)
	if snap, err := c.Handshake(ctx(t)); err != nil || !snap.Cached() {
		t.Fatalf("Handshake: cached=%v err=%v", snap != nil && snap.Cached(), err)
	}
	if _, err := c.ApplyBatch(ctx(t), applyBatchRequestOfSize(defaultApplyBatchItemCap+1)); err != nil {
		t.Fatalf("ApplyBatch over the floor refused from the borrowed copy: %v", err)
	}
	if n := contextReads(rec); n != 1 {
		t.Errorf("context reads = %d, want exactly 1 (the live re-read)", n)
	}
}

// tokenIdentity is staticToken whose identity follows the token it holds, so
// a 401 refresh moves it.
type tokenIdentity struct {
	staticToken
}

func (s *tokenIdentity) CredentialIdentity(context.Context) (string, error) {
	return "id-" + s.tokens[0], nil
}

// A context read that crossed a credential change (the first token refused,
// refreshed, retried) is not stored under the identity resolved before the
// read: that identity never fetched it. The next process reads the server.
func TestAContextReadAcrossACredentialRefreshIsNotStored(t *testing.T) {
	cache := newMemContextCache()
	creds := &tokenIdentity{staticToken{tokens: []string{"t1", "t2"}, retry: true}}
	c, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer t1" {
			problemJSON(w, http.StatusUnauthorized, `{"status":401,"code":"unauthorized"}`)
			return
		}
		_, _ = io.WriteString(w, contextBody("v0", "proj-1", "issues.get"))
	})
	c.UseContextCache(cache)
	snap, err := c.Handshake(ctx(t))
	if err != nil || snap.Cached() {
		t.Fatalf("Handshake: cached=%v err=%v", snap != nil && snap.Cached(), err)
	}
	if creds.refreshN != 1 || contextReads(rec) != 2 {
		t.Fatalf("setup: refreshes=%d context requests=%d, want one 401 refresh and a retry", creds.refreshN, contextReads(rec))
	}
	if cache.stores != 0 || cache.has("id-t1") || cache.has("id-t2") {
		t.Errorf("stores=%d id-t1=%v id-t2=%v, want a body read across the refresh left unstored", cache.stores, cache.has("id-t1"), cache.has("id-t2"))
	}
	// Later invalidations target the identity the process now holds.
	if key := c.recordedContextCacheKey(); key == nil || key.identity != "id-t2" {
		t.Errorf("recorded identity = %+v, want id-t2", key)
	}
}

// A live re-read whose body fails a gate drops the borrowed snapshot as well
// as the disk entry: no later decision in the process answers from it.
func TestAGateErrorOnALiveReReadDropsTheBorrowedSnapshot(t *testing.T) {
	cache := newMemContextCache()
	cache.put(t, "id-1", contextBody("v0", "proj-1", "issues.get"))
	creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	c, _ := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, serveContext(contextBody("v0", "proj-2", "issues.get")))
	c.UseContextCache(cache)
	if snap, err := c.Handshake(ctx(t)); err != nil || !snap.Cached() {
		t.Fatalf("Handshake: cached=%v err=%v", snap != nil && snap.Cached(), err)
	}
	var mismatch *ProjectMismatchError
	if _, err := c.LiveHandshake(ctx(t)); !errors.As(err, &mismatch) {
		t.Fatalf("LiveHandshake: %v, want the project mismatch", err)
	}
	if held := c.HeldHandshake(); held != nil {
		t.Errorf("the borrowed snapshot survived a gate error: %+v", held)
	}
	if cache.has("id-1") {
		t.Error("the disk entry survived a gate error")
	}
}
