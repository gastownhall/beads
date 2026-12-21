package wire

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
)

// memContextCache is a ContextCache in memory that records how it was used.
type memContextCache struct {
	mu          sync.Mutex
	entries     map[string]apigen.ContextResponse
	loads       int
	stores      int
	invalidated []string
}

func newMemContextCache() *memContextCache {
	return &memContextCache{entries: map[string]apigen.ContextResponse{}}
}

func (m *memContextCache) Load(identity string) (apigen.ContextResponse, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loads++
	body, ok := m.entries[identity]
	return body, ok
}

func (m *memContextCache) Store(identity string, body apigen.ContextResponse) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stores++
	m.entries[identity] = body
}

func (m *memContextCache) Invalidate(identity string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.invalidated = append(m.invalidated, identity)
	delete(m.entries, identity)
}

func (m *memContextCache) has(identity string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.entries[identity]
	return ok
}

func (m *memContextCache) put(t *testing.T, identity, body string) {
	t.Helper()
	var res apigen.ContextResponse
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("decode context fixture: %v", err)
	}
	m.entries[identity] = res
}

// identifiedToken is staticToken with a stable identity.
type identifiedToken struct {
	staticToken
	identity string
}

func (s *identifiedToken) CredentialIdentity(context.Context) (string, error) {
	return s.identity, nil
}

func TestHandshakeServesACachedContextWithoutReadingTheServer(t *testing.T) {
	cache := newMemContextCache()
	cache.put(t, "id-1", contextBody("v0", "proj-1", "issues.list"))
	creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	c, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, serveContext(contextBody("v0", "proj-1", "issues.list")))
	c.UseContextCache(cache)

	snap, err := c.Handshake(ctx(t))
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if !snap.Cached() || snap.Context.ProjectId != "proj-1" || !snap.Has("issues.list") {
		t.Errorf("snapshot = %+v cached=%v, want the cached proj-1 body", snap.Context, snap.Cached())
	}
	if n := rec.count(); n != 0 {
		t.Errorf("a cached context still cost %d requests", n)
	}
}

func TestHandshakeStoresWhatItReadUnderTheCredentialIdentity(t *testing.T) {
	cache := newMemContextCache()
	creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	c, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, serveContext(contextBody("v0", "proj-1", "issues.list")))
	c.UseContextCache(cache)

	snap, err := c.Handshake(ctx(t))
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if snap.Cached() {
		t.Error("a snapshot read from the server reports itself cached")
	}
	if contextReads(rec) != 1 || !cache.has("id-1") || cache.stores != 1 {
		t.Errorf("reads=%d stored=%v stores=%d, want one read stored under id-1", contextReads(rec), cache.has("id-1"), cache.stores)
	}
	// A second handshake in the same process is the in-process memo's.
	if _, err := c.Handshake(ctx(t)); err != nil || contextReads(rec) != 1 {
		t.Errorf("second Handshake: err=%v reads=%d", err, contextReads(rec))
	}
}

func TestHandshakeNeverRefusesFromACachedContext(t *testing.T) {
	for name, cached := range map[string]string{
		"another project":    contextBody("v0", "proj-other", "issues.list"),
		"another api":        contextBody("v9", "proj-1", "issues.list"),
		"a newer wire shape": `{"api_version":"v0","project_id":"proj-1","capabilities":[],"wire_revision":999999}`,
	} {
		t.Run(name, func(t *testing.T) {
			cache := newMemContextCache()
			cache.put(t, "id-1", cached)
			creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
			c, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, serveContext(contextBody("v0", "proj-1", "issues.list")))
			c.UseContextCache(cache)

			snap, err := c.Handshake(ctx(t))
			if err != nil {
				t.Fatalf("Handshake refused from the cached copy: %v", err)
			}
			if snap.Cached() || contextReads(rec) != 1 || len(cache.invalidated) != 1 {
				t.Errorf("cached=%v reads=%d invalidated=%v, want the bad entry dropped and the server asked", snap.Cached(), contextReads(rec), cache.invalidated)
			}
		})
	}
}

func TestHandshakeDropsTheCacheWhenTheServerItselfFailsAGate(t *testing.T) {
	cache := newMemContextCache()
	creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	c, _ := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, serveContext(contextBody("v0", "proj-other")))
	c.UseContextCache(cache)

	if _, err := c.Handshake(ctx(t)); !errors.Is(err, ErrProjectMismatch) {
		t.Fatalf("Handshake = %v, want the project mismatch", err)
	}
	if cache.stores != 0 || len(cache.invalidated) != 1 {
		t.Errorf("stores=%d invalidated=%v, want nothing stored and the entry dropped", cache.stores, cache.invalidated)
	}
}

func TestPreflightAsksTheServerBeforeRefusingFromACachedContext(t *testing.T) {
	cache := newMemContextCache()
	// The cached copy predates the server gaining issues.create.
	cache.put(t, "id-1", contextBody("v0", "proj-1", "issues.list"))
	creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	c, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, serveContext(contextBody("v0", "proj-1", "issues.list", "issues.create")))
	c.UseContextCache(cache)

	if err := c.Preflight(ctx(t), OpCreateIssue); err != nil {
		t.Fatalf("Preflight(createIssue) refused from a stale cached copy: %v", err)
	}
	if contextReads(rec) != 1 {
		t.Errorf("context reads = %d, want 1 (the live re-read)", contextReads(rec))
	}
	// The re-read refreshed the cache for the next process.
	if body := cache.entries["id-1"]; len(body.Capabilities) != 2 {
		t.Errorf("cache after the re-read = %v, want the server's two capabilities", body.Capabilities)
	}
	// A capability the live server lacks too is still refused, with no third read.
	if err := c.Preflight(ctx(t), OpUpdateIssue); !errors.Is(err, ErrCapabilityAbsent) {
		t.Errorf("Preflight(updateIssue) = %v, want the capability refusal", err)
	}
	if contextReads(rec) != 1 {
		t.Errorf("context reads = %d after a live refusal, want still 1", contextReads(rec))
	}
}

func TestLiveHandshakeNeverAnswersFromTheCache(t *testing.T) {
	cache := newMemContextCache()
	cache.put(t, "id-1", contextBody("v0", "proj-1", "issues.list"))
	creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	c, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, serveContext(contextBody("v0", "proj-1", "issues.list", "policy.external_dependencies")))
	c.UseContextCache(cache)

	if snap, err := c.Handshake(ctx(t)); err != nil || !snap.Cached() {
		t.Fatalf("Handshake: cached=%v err=%v", snap != nil && snap.Cached(), err)
	}
	snap, err := c.LiveHandshake(ctx(t))
	if err != nil {
		t.Fatalf("LiveHandshake: %v", err)
	}
	if snap.Cached() || !snap.Has("policy.external_dependencies") || contextReads(rec) != 1 {
		t.Errorf("cached=%v caps=%v reads=%d, want the server's own answer", snap.Cached(), snap.Capabilities(), contextReads(rec))
	}
	// A live snapshot already in hand is reused, and Handshake now returns it.
	if again, err := c.LiveHandshake(ctx(t)); err != nil || again != snap || contextReads(rec) != 1 {
		t.Errorf("second LiveHandshake: same=%v err=%v reads=%d", again == snap, err, contextReads(rec))
	}
	if h, _ := c.Handshake(ctx(t)); h != snap {
		t.Error("Handshake after LiveHandshake did not return the live snapshot")
	}
}

func TestContextCacheNeedsAStableCredentialIdentity(t *testing.T) {
	cache := newMemContextCache()
	cache.put(t, AnonymousCredentialIdentity, contextBody("v0", "proj-1"))

	// A provider that cannot name its caller gets no cache at all.
	c, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, &staticToken{tokens: []string{"t"}}, serveContext(contextBody("v0", "proj-1")))
	c.UseContextCache(cache)
	if _, err := c.Handshake(ctx(t)); err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if contextReads(rec) != 1 || cache.loads != 0 || cache.stores != 0 {
		t.Errorf("reads=%d loads=%d stores=%d, want the server read and the cache untouched", contextReads(rec), cache.loads, cache.stores)
	}

	// No credential at all is the anonymous identity.
	anon, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, nil, serveContext(contextBody("v0", "proj-1")))
	anon.UseContextCache(cache)
	if snap, err := anon.Handshake(ctx(t)); err != nil || !snap.Cached() || rec.count() != 0 {
		t.Errorf("anonymous Handshake: err=%v cached=%v requests=%d", err, snap != nil && snap.Cached(), rec.count())
	}
}

func TestAnAnswerThatSaysTheServerChangedDropsTheCachedContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		code int
		drop bool
	}{
		{"wire revision unsupported", `{"status":400,"code":"invalid_argument","reason":"wire_revision_unsupported"}`, 400, true},
		{"project mismatch", `{"status":400,"code":"invalid_argument","reason":"project_mismatch","server_project_id":"proj-2"}`, 400, true},
		{"unknown parameter", `{"status":400,"code":"invalid_argument","reason":"unknown_parameter","param":"x"}`, 400, true},
		{"a route the front door lacks", `not found`, 404, true},
		{"an entity that does not exist", `{"status":404,"code":"not_found"}`, 404, false},
		{"an ordinary validation refusal", `{"status":400,"code":"invalid_argument","param":"title"}`, 400, false},
		{"a rate limit", `{"status":429,"code":"RATE_LIMITED"}`, 429, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newMemContextCache()
			cache.put(t, "id-1", contextBody("v0", "proj-1", "issues.get"))
			creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
			c, _ := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, func(w http.ResponseWriter, r *http.Request) {
				problemJSON(w, tc.code, tc.body)
			})
			c.UseContextCache(cache)
			// The identity is resolved and recorded by the handshake; this
			// one borrows the entry without a request.
			if snap, err := c.Handshake(ctx(t)); err != nil || !snap.Cached() {
				t.Fatalf("Handshake: cached=%v err=%v", snap != nil && snap.Cached(), err)
			}
			err := c.Do(ctx(t), Request{Op: OpGetIssue, Method: http.MethodGet, Path: "/v0/beads/issues/bd-1"}, &apigen.Issue{})
			if err == nil {
				t.Fatal("Do succeeded against a refusing server")
			}
			if dropped := !cache.has("id-1"); dropped != tc.drop {
				t.Errorf("dropped = %v, want %v (err %v)", dropped, tc.drop, err)
			}
		})
	}
}

func TestInvalidateContextCacheDropsOnlyABorrowedSnapshot(t *testing.T) {
	cache := newMemContextCache()
	creds := &identifiedToken{staticToken: staticToken{tokens: []string{"t"}}, identity: "id-1"}
	c, _ := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, serveContext(contextBody("v0", "proj-1")))
	c.UseContextCache(cache)
	if _, err := c.Handshake(ctx(t)); err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if c.InvalidateContextCache() || !cache.has("id-1") {
		t.Error("a snapshot this process read itself was dropped from the cache")
	}

	other, _ := newTestClient(t, Options{ExpectProjectID: "proj-1"}, creds, serveContext(contextBody("v0", "proj-1")))
	other.UseContextCache(cache)
	if snap, err := other.Handshake(ctx(t)); err != nil || !snap.Cached() {
		t.Fatalf("Handshake: cached=%v err=%v", snap != nil && snap.Cached(), err)
	}
	if !other.InvalidateContextCache() || cache.has("id-1") {
		t.Error("a borrowed snapshot's entry was not dropped")
	}
}
