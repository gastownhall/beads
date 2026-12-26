package httpclient

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
)

func testContextCache(t *testing.T, dir, projectID string, now time.Time) *diskContextCache {
	t.Helper()
	return &diskContextCache{
		dir:       dir,
		url:       "https://example.com",
		projectID: projectID,
		ttl:       30 * time.Second,
		now:       func() time.Time { return now },
	}
}

// userCacheEnv are the variables os.UserCacheDir reads: XDG_CACHE_HOME on
// Linux and the BSDs, HOME on darwin ($HOME/Library/Caches) and LocalAppData
// on Windows. Pointing all three at one directory keeps a test off the real
// user cache on every platform.
var userCacheEnv = []string{"XDG_CACHE_HOME", "HOME", "LocalAppData"}

// isolateUserCache points the user cache directory at a fresh temp dir for t.
func isolateUserCache(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range userCacheEnv {
		t.Setenv(name, dir)
	}
}

func TestContextCacheRoundTripsUntilItAgesOut(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "http-context")
	now := time.Now()
	body := apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a", Capabilities: []string{"issues.list"}}

	testContextCache(t, dir, "prj_a", now).Store("bearer:one", body)
	got, ok := testContextCache(t, dir, "prj_a", now.Add(29*time.Second)).Load("bearer:one")
	if !ok || got.ProjectId != "prj_a" || len(got.Capabilities) != 1 {
		t.Fatalf("Load = %+v, %v; want the stored body", got, ok)
	}
	for name, load := range map[string]func() bool{
		"aged out": func() bool {
			_, ok := testContextCache(t, dir, "prj_a", now.Add(30*time.Second)).Load("bearer:one")
			return ok
		},
		"from the future": func() bool {
			_, ok := testContextCache(t, dir, "prj_a", now.Add(-time.Second)).Load("bearer:one")
			return ok
		},
		"another credential": func() bool { _, ok := testContextCache(t, dir, "prj_a", now).Load("bearer:two"); return ok },
		"another project":    func() bool { _, ok := testContextCache(t, dir, "prj_b", now).Load("bearer:one"); return ok },
	} {
		if load() {
			t.Errorf("an entry %s was served", name)
		}
	}

	testContextCache(t, dir, "prj_a", now).Invalidate("bearer:one")
	if _, ok := testContextCache(t, dir, "prj_a", now).Load("bearer:one"); ok {
		t.Error("an invalidated entry was served")
	}
}

func TestContextCacheFilesArePrivateAndHoldNoIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "http-context")
	identity := "bearer:0123456789abcdef"
	testContextCache(t, dir, "prj_a", time.Now()).Store(identity, apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a"})

	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir mode = %v, %v; want 0700", info.Mode().Perm(), err)
	}
	all, err := os.ReadDir(dir)
	var entries []os.DirEntry
	for _, e := range all {
		if strings.HasSuffix(e.Name(), ".json") {
			entries = append(entries, e)
		}
	}
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %v, %v; want exactly one entry file", all, err)
	}
	if strings.Contains(entries[0].Name(), "0123456789abcdef") {
		t.Errorf("the file name %q carries the identity", entries[0].Name())
	}
	path := filepath.Join(dir, entries[0].Name())
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode = %v, %v; want 0600", info.Mode().Perm(), err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "0123456789abcdef") {
		t.Error("the cache file carries the credential identity")
	}
}

func TestContextCacheSurvivesConcurrentWriters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "http-context")
	now := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := testContextCache(t, dir, "prj_a", now)
			c.Store("bearer:one", apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a"})
			if got, ok := c.Load("bearer:one"); ok && got.ProjectId != "prj_a" {
				t.Errorf("a concurrent Load saw a torn entry: %+v", got)
			}
		}()
	}
	wg.Wait()
	if _, ok := testContextCache(t, dir, "prj_a", now).Load("bearer:one"); !ok {
		t.Error("no entry survived concurrent stores")
	}
}

func TestContextCachePrunesEntriesNobodyRefreshed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "http-context")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "stale.json")
	if err := os.WriteFile(stale, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * contextCacheMaxAge)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	testContextCache(t, dir, "prj_a", time.Now()).Store("bearer:one", apigen.ContextResponse{})
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a stale entry survived a store: %v", err)
	}
}

func TestNewContextCacheNeedsAProjectPinAndATTL(t *testing.T) {
	isolateUserCache(t)
	url := mustParseURL(t, "https://example.com")
	if newContextCache(Target{BaseURL: url}) != nil {
		t.Error("a workspace with no project pin got a context cache")
	}
	for _, off := range []string{"0", "off", "OFF", "soon", "-5s"} {
		t.Setenv(ContextCacheTTLEnv, off)
		if newContextCache(Target{BaseURL: url, ExpectProjectID: "prj_a"}) != nil {
			t.Errorf("%s=%q left the context cache on", ContextCacheTTLEnv, off)
		}
	}
	for raw, want := range map[string]time.Duration{"": DefaultContextCacheTTL, "45": 45 * time.Second, "1m": time.Minute} {
		t.Setenv(ContextCacheTTLEnv, raw)
		if got := contextCacheTTL(); got != want {
			t.Errorf("%s=%q: TTL %v, want %v", ContextCacheTTLEnv, raw, got, want)
		}
	}
	t.Setenv(ContextCacheTTLEnv, "")
	// os.UserCacheDir, not XDG_CACHE_HOME: darwin and Windows ignore that.
	base, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("UserCacheDir: %v", err)
	}
	if c := newContextCache(Target{BaseURL: url, ExpectProjectID: "prj_a"}); c == nil || c.dir != filepath.Join(base, "beads", "http-context") {
		t.Errorf("context cache = %+v, want one under the user cache dir", c)
	}
}

func TestBearerCredentialIdentityIsADigestOfTheToken(t *testing.T) {
	base := mustParseURL(t, "https://example.com")
	identity := func(token string) string {
		t.Helper()
		t.Setenv(TokenEnv, token)
		t.Setenv(TokenCommandEnv, "")
		id, err := NewBearerProvider(base).CredentialIdentity(t.Context())
		if err != nil {
			t.Fatalf("CredentialIdentity: %v", err)
		}
		return id
	}
	one, again, two := identity("example.com=synthetic-token-one"), identity("example.com=synthetic-token-one"), identity("example.com=synthetic-token-two")
	if one != again || one == two {
		t.Errorf("identities one=%q again=%q two=%q; want stable per token and distinct across tokens", one, again, two)
	}
	if strings.Contains(one, "synthetic-token") {
		t.Errorf("identity %q carries the token", one)
	}
	if anon := identity(""); anon != wire.AnonymousCredentialIdentity {
		t.Errorf("no token: identity %q, want %q", anon, wire.AnonymousCredentialIdentity)
	}
	// The plaintext guard forwards it.
	t.Setenv(TokenEnv, "example.com=synthetic-token-one")
	guarded := guardInsecureCredential(Target{BaseURL: mustParseURL(t, "http://example.com")}, NewBearerProvider(base), false, false)
	if ider, ok := guarded.(wire.CredentialIdentifier); !ok {
		t.Error("the plaintext guard hides the inner provider's identity")
	} else if id, err := ider.CredentialIdentity(t.Context()); err != nil || id != one {
		t.Errorf("guarded identity = %q, %v; want %q", id, err, one)
	}
}

// countingContextServer is a bd serve stand-in that answers the context and counts
// the reads.
type countingContextServer struct {
	mu    sync.Mutex
	reads int
	body  string
}

func (s *countingContextServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func newCountingContextServer(t *testing.T, body string) (*countingContextServer, *httptest.Server) {
	t.Helper()
	cs := &countingContextServer{body: body}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == wire.PathContext {
			cs.mu.Lock()
			cs.reads++
			cs.mu.Unlock()
			_, _ = io.WriteString(w, cs.body)
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"status":404,"code":"not_found"}`)
	}))
	t.Cleanup(srv.Close)
	return cs, srv
}

// storeWithContextCache is one bd process's store: its own transport, the
// shared on-disk cache.
func storeWithContextCache(t *testing.T, srv *httptest.Server, target Target) *Store {
	t.Helper()
	conn, err := DialWith(target, nil, DialOptions{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("DialWith: %v", err)
	}
	s := New(target, conn, nil)
	cache := newContextCache(target)
	if cache == nil {
		t.Fatal("no context cache for a pinned target")
	}
	conn.UseContextCache(cache)
	return s
}

func TestStoresInLaterProcessesShareOneContextRead(t *testing.T) {
	isolateUserCache(t)
	t.Setenv(ContextCacheTTLEnv, "")
	cs, srv := newCountingContextServer(t, `{"api_version":"v0","project_id":"prj_a","capabilities":["issues.list"]}`)
	target := Target{BaseURL: mustParseURL(t, srv.URL), ExpectProjectID: "prj_a"}

	if _, err := storeWithContextCache(t, srv, target).snapshot(t.Context()); err != nil {
		t.Fatalf("first store: %v", err)
	}
	if _, err := storeWithContextCache(t, srv, target).snapshot(t.Context()); err != nil {
		t.Fatalf("second store: %v", err)
	}
	if n := cs.count(); n != 1 {
		t.Fatalf("two processes read the context %d times, want 1", n)
	}

	// A claim or close asks the server, not the cache.
	live := storeWithContextCache(t, srv, target)
	if _, err := live.ServerEnforcesExternalDependencyPolicy(storage.WithLivePolicyProbe(t.Context())); err != nil {
		t.Fatalf("live policy probe: %v", err)
	}
	if n := cs.count(); n != 2 {
		t.Errorf("a live policy probe read the context %d times in total, want 2 (one of its own)", n)
	}

	// So does a ping.
	if err := storeWithContextCache(t, srv, target).Ping(t.Context()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if n := cs.count(); n != 3 {
		t.Errorf("a ping read the context %d times in total, want 3 (one of its own)", n)
	}
}

func TestAStoreRefusalFromACachedContextDropsIt(t *testing.T) {
	isolateUserCache(t)
	t.Setenv(ContextCacheTTLEnv, "")
	cs, srv := newCountingContextServer(t, `{"api_version":"v0","project_id":"prj_a","capabilities":["issues.list"]}`)
	target := Target{BaseURL: mustParseURL(t, srv.URL), ExpectProjectID: "prj_a"}

	// The first process reads and caches; its own refusal keeps the entry.
	first := storeWithContextCache(t, srv, target)
	if _, err := first.snapshot(t.Context()); err != nil {
		t.Fatalf("first store: %v", err)
	}
	_ = first.unsupportedCapability("Reader.List", "issues.list.some_filter")

	// The second borrows it, refuses from it, and drops it.
	second := storeWithContextCache(t, srv, target)
	if _, err := second.snapshot(t.Context()); err != nil {
		t.Fatalf("second store: %v", err)
	}
	if n := cs.count(); n != 1 {
		t.Fatalf("context reads = %d before the refusal, want 1", n)
	}
	_ = second.unsupportedCapability("Reader.List", "issues.list.some_filter")

	// So the third asks the server.
	if _, err := storeWithContextCache(t, srv, target).snapshot(t.Context()); err != nil {
		t.Fatalf("third store: %v", err)
	}
	if n := cs.count(); n != 2 {
		t.Errorf("context reads = %d, want 2 (the refusal dropped the borrowed copy)", n)
	}
}
