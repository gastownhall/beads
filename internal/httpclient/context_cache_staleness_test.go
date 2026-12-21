package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// templateServer is a bd serve stand-in for one template row, bd-1: it
// answers the context, a GET of the row, and a PATCH. knowsAllowTemplate
// says whether its updateIssue knows `allow_template`: a server without
// issues.update.allowTemplate refuses the member as unknown and has no
// template guard (as v1.3.x did); one that knows it guards the template and
// refuses an edit not sent with `allow_template: true` (409
// template_read_only), as bd serve does.
type templateServer struct {
	mu                 sync.Mutex
	context            string
	knowsAllowTemplate bool
	reads, gets        int
	patches            []map[string]json.RawMessage
}

func newTemplateServer(t *testing.T, liveContext string, knowsAllowTemplate bool) (*templateServer, *httptest.Server) {
	t.Helper()
	ts := &templateServer{context: liveContext, knowsAllowTemplate: knowsAllowTemplate}
	issuePath, _ := wire.IssuePath("bd-1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		problem := func(status int, body string) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == wire.PathContext:
			ts.reads++
			_, _ = io.WriteString(w, ts.context)
		case r.Method == http.MethodGet && r.URL.Path == issuePath:
			ts.gets++
			raw, _ := json.Marshal(types.IssueDetails{Issue: types.Issue{ID: "bd-1", Title: "tmpl", IsTemplate: true, Status: types.StatusOpen}})
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			m["revision"] = "1"
			_ = json.NewEncoder(w).Encode(m)
		case r.Method == http.MethodPatch && r.URL.Path == issuePath:
			var members map[string]json.RawMessage
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &members)
			ts.patches = append(ts.patches, members)
			allow, sent := members["allow_template"]
			switch {
			case sent && !ts.knowsAllowTemplate:
				problem(http.StatusBadRequest, `{"status":400,"code":"invalid_argument","reason":"unknown_parameter","param":"allow_template"}`)
				return
			case ts.knowsAllowTemplate && string(allow) != "true":
				problem(http.StatusConflict, `{"status":409,"code":"template_read_only","detail":"this issue is a template, and templates are read-only; pour it to create work"}`)
				return
			}
			_, _ = io.WriteString(w, `{"changed":true,"revision":"3","issue":{"id":"bd-1","title":"edited","status":"open","is_template":true}}`)
		default:
			problem(http.StatusNotFound, `{"status":404,"code":"not_found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return ts, srv
}

// updateTemplate runs one `bd update bd-1 --title edited` against srv, with
// the context cache seeded with cached (nil: not seeded) and ttl as the
// cache knob.
func updateTemplate(t *testing.T, srv *httptest.Server, ttl string, cached []string) (error, Target) {
	t.Helper()
	return updateTemplateWith(t, srv, ttl, cached, issueops.UpdateRequest{Actor: "writer", IssueID: "bd-1", Patch: issueops.IssuePatch{Title: set("edited")}})
}

// updateTemplateWith is updateTemplate for req, in a fresh user cache dir.
func updateTemplateWith(t *testing.T, srv *httptest.Server, ttl string, cached []string, req issueops.UpdateRequest) (error, Target) {
	t.Helper()
	isolateUserCache(t)
	t.Setenv(ContextCacheTTLEnv, ttl)
	target := Target{BaseURL: mustParseURL(t, srv.URL), ExpectProjectID: "prj_a"}
	if cached != nil {
		newContextCache(target).Store(wire.AnonymousCredentialIdentity, apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a", Capabilities: cached})
	}
	conn, err := DialWith(target, nil, DialOptions{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if c := newContextCache(target); c != nil {
		conn.UseContextCache(c)
	}
	lc, err := New(target, conn, nil).IssueLifecycle()
	if err != nil {
		t.Fatal(err)
	}
	_, err = lc.Update(t.Context(), req)
	return err, target
}

// issues.update.allowTemplate answered from a BORROWED copy skips the
// client's template guard, so the update says allow_template:false out loud:
// a server rolled back below the token (no guard of its own) refuses it
// visibly rather than editing the template, and the entry is dropped.
func TestABorrowedAllowTemplateSendsTheMemberAnOlderServerRefuses(t *testing.T) {
	base := []string{"issues.list", "issues.get", "issues.update"}
	withToken := append(append([]string{}, base...), wire.CapIssuesUpdateAllowTemplate)

	t.Run("server rolled back below the token", func(t *testing.T) {
		ts, srv := newTemplateServer(t, contextJSON("prj_a", base...), false)
		err, target := updateTemplate(t, srv, "", withToken)
		var prob *wire.ProblemError
		if !errors.As(err, &prob) || prob.Reason != wire.ReasonUnknownParameter {
			t.Fatalf("err = %v, want the server's visible unknown_parameter", err)
		}
		if len(ts.patches) != 1 || string(ts.patches[0]["allow_template"]) != "false" {
			t.Errorf("patches = %v, want one PATCH carrying allow_template:false", ts.patches)
		}
		if ts.reads != 0 || ts.gets != 0 {
			t.Errorf("context reads=%d pre-reads=%d, want 0 and 0 (no extra round trip)", ts.reads, ts.gets)
		}
		if _, ok := newContextCache(target).Load(wire.AnonymousCredentialIdentity); ok {
			t.Error("the stale entry survived the unknown_parameter answer")
		}
	})
	t.Run("server that has the token guards the explicit false", func(t *testing.T) {
		ts, srv := newTemplateServer(t, contextJSON("prj_a", withToken...), true)
		if err, _ := updateTemplate(t, srv, "", withToken); !errors.Is(err, issueops.ErrTemplateReadOnly) {
			t.Fatalf("err = %v, want the server's template refusal", err)
		}
		if len(ts.patches) != 1 || string(ts.patches[0]["allow_template"]) != "false" || ts.reads != 0 {
			t.Errorf("patches=%v reads=%d, want allow_template:false and no context read", ts.patches, ts.reads)
		}
	})
	t.Run("a live answer leaves the request unchanged", func(t *testing.T) {
		ts, srv := newTemplateServer(t, contextJSON("prj_a", withToken...), true)
		if err, _ := updateTemplate(t, srv, "off", nil); !errors.Is(err, issueops.ErrTemplateReadOnly) {
			t.Fatalf("err = %v, want the server's template refusal", err)
		}
		if len(ts.patches) != 1 || ts.reads != 1 {
			t.Fatalf("patches=%d reads=%d, want one PATCH after one live read", len(ts.patches), ts.reads)
		}
		if _, sent := ts.patches[0]["allow_template"]; sent {
			t.Errorf("a request made on a live answer carries allow_template: %v", ts.patches[0])
		}
	})
	t.Run("control: cache off against the rolled-back server", func(t *testing.T) {
		ts, srv := newTemplateServer(t, contextJSON("prj_a", base...), false)
		err, _ := updateTemplate(t, srv, "off", nil)
		if !errors.Is(err, issueops.ErrTemplateReadOnly) {
			t.Errorf("err = %v, want the client's template refusal", err)
		}
		if ts.reads != 1 || ts.gets != 1 || len(ts.patches) != 0 {
			t.Errorf("reads=%d pre-reads=%d patches=%d, want 1, 1, 0", ts.reads, ts.gets, len(ts.patches))
		}
	})
}

// A stand-down (`bd label`, `bd set-state`: AllowTemplate) is stripped only
// against a server without issues.update.allowTemplate, so a borrowed
// "absent" is confirmed live first: a server that gained the token since
// guards the template and would refuse the stripped edit in every process
// until the entry aged out.
func TestABorrowedAllowTemplateAbsenceIsConfirmedBeforeAStandDownIsStripped(t *testing.T) {
	base := []string{"issues.list", "issues.get", "issues.update"}
	withToken := append(append([]string{}, base...), wire.CapIssuesUpdateAllowTemplate)
	standDown := issueops.UpdateRequest{Actor: "writer", IssueID: "bd-1", AllowTemplate: true, Patch: issueops.IssuePatch{Title: set("edited")}}

	ts, srv := newTemplateServer(t, contextJSON("prj_a", withToken...), true)
	err, target := updateTemplateWith(t, srv, "", base, standDown)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if ts.reads != 1 {
		t.Errorf("context reads = %d, want 1 (the borrowed absence confirmed live)", ts.reads)
	}
	if len(ts.patches) != 1 || string(ts.patches[0]["allow_template"]) != "true" {
		t.Errorf("patches = %v, want one PATCH carrying allow_template:true", ts.patches)
	}
	if got, ok := newContextCache(target).Load(wire.AnonymousCredentialIdentity); !ok || !slices.Contains(got.Capabilities, wire.CapIssuesUpdateAllowTemplate) {
		t.Errorf("cache entry = %v, %v; want it refreshed from the live read", got.Capabilities, ok)
	}
}

// sweepServer answers the context (counting reads) and POST issues:sweep,
// recording each sweep's members.
type sweepServer struct {
	mu     sync.Mutex
	reads  int
	bodies []map[string]json.RawMessage
}

func newSweepServer(t *testing.T, liveContext string) (*sweepServer, *httptest.Server) {
	t.Helper()
	ss := &sweepServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ss.mu.Lock()
		defer ss.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == wire.PathContext:
			ss.reads++
			_, _ = io.WriteString(w, liveContext)
		case r.Method == http.MethodPost && r.URL.Path == wire.PathIssuesSweep:
			var members map[string]json.RawMessage
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &members)
			ss.bodies = append(ss.bodies, members)
			raw, _ := json.Marshal(apigen.SweepResult{})
			_, _ = w.Write(raw)
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"status":404,"code":"not_found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return ss, srv
}

// An unprotected sweep on a borrowed "absent" of issues.sweep.liveDependents
// would leave protect_live_dependents off the wire, which a server that has
// gained the token since reads as protect-on. So the absence is confirmed
// live, and the member goes out as the caller asked.
func TestAnUnprotectedSweepConfirmsABorrowedLiveDependentsAbsence(t *testing.T) {
	live := []string{"issues.list", "issues.sweep", wire.CapSweepLiveDependents, wire.CapSweepRetainedTypes, wire.CapSweepRetainIDs}
	for _, tc := range []struct {
		name   string
		cached []string
		retain bool
	}{
		{"plain sweep", []string{"issues.list", "issues.sweep", wire.CapSweepRetainedTypes}, false},
		{"retain-ids sweep", []string{"issues.list", "issues.sweep", wire.CapSweepRetainedTypes, wire.CapSweepRetainIDs}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateUserCache(t)
			t.Setenv(ContextCacheTTLEnv, "")
			ss, srv := newSweepServer(t, contextJSON("prj_a", live...))
			target := Target{BaseURL: mustParseURL(t, srv.URL), ExpectProjectID: "prj_a"}
			newContextCache(target).Store(wire.AnonymousCredentialIdentity, apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a", Capabilities: tc.cached})
			conn, err := DialWith(target, nil, DialOptions{HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			conn.UseContextCache(newContextCache(target))
			sw, err := New(target, conn, nil).Sweeper()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sw.Sweep(t.Context(), issueops.SweepRequest{Tier: issueops.SweepEphemeral, Actor: "gc", RetainIDs: tc.retain}); err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			if len(ss.bodies) != 1 {
				t.Fatalf("sweeps = %d, want 1", len(ss.bodies))
			}
			if v, sent := ss.bodies[0]["protect_live_dependents"]; !sent || string(v) != "false" {
				t.Errorf("protect_live_dependents sent=%v value=%s, want an explicit false", sent, v)
			}
			if ss.reads != 1 {
				t.Errorf("context reads = %d, want 1", ss.reads)
			}
		})
	}
}

// The molecule probers answer a refusal `bd close` makes from their false
// (--continue refuses; the holder's close keeps its local assignee check), so
// a borrowed "absent" is confirmed live before either answers false.
func TestTheMoleculeProbersConfirmABorrowedAbsence(t *testing.T) {
	advance, _ := wire.CapabilityFor(wire.OpAdvanceMolecule)
	live := []string{"issues.list", advance, wire.CapCloseAutoCloseMolecule}

	s, cs := borrowingStore(t, []string{"issues.list"}, live...)
	served, err := storage.ServesMoleculeAdvance(t.Context(), s)
	if err != nil || !served {
		t.Errorf("ServesMoleculeAdvance = %v, %v; want the live true", served, err)
	}
	wantOneLiveRead(t, s, cs)

	s, cs = borrowingStore(t, []string{"issues.list"}, live...)
	if !storage.ServesMoleculeAutoClose(t.Context(), s) {
		t.Error("ServesMoleculeAutoClose answered the borrowed false")
	}
	wantOneLiveRead(t, s, cs)
}

// `bd blocked --flags --raw` refuses on the blocked-column prober's false, so
// a borrowed "absent" is confirmed live before the prober answers it.
func TestTheBlockedColumnProberConfirmsABorrowedAbsence(t *testing.T) {
	s, cs := borrowingStore(t, []string{"issues.list"}, "issues.list", wire.CapBlockingIsBlockedColumn)
	served, err := s.ServesBlockedColumn(t.Context())
	if err != nil || !served {
		t.Errorf("ServesBlockedColumn = %v, %v; want the live true", served, err)
	}
	wantOneLiveRead(t, s, cs)
}

// racingConn makes another goroutine's live re-read land right after the
// store's first read of the handshake memo, whichever of the three reads that
// is, so a store that took the body and the origin from two reads would pair
// a borrowed body with a live origin.
type racingConn struct {
	*Conn
	once sync.Once
}

func (r *racingConn) race(ctx context.Context) {
	r.once.Do(func() { _, _ = r.Conn.LiveHandshake(ctx) })
}

func (r *racingConn) ServerContext(ctx context.Context) (*apigen.ContextResponse, error) {
	res, err := r.Conn.ServerContext(ctx)
	if err == nil {
		r.race(ctx)
	}
	return res, err
}

func (r *racingConn) HandshakeContext(ctx context.Context) (*apigen.ContextResponse, bool, error) {
	res, borrowed, err := r.Conn.HandshakeContext(ctx)
	if err == nil {
		r.race(ctx)
	}
	return res, borrowed, err
}

func (r *racingConn) HeldServerContext() (*apigen.ContextResponse, bool) {
	res, borrowed := r.Conn.HeldServerContext()
	r.race(context.Background())
	return res, borrowed
}

// servesCapability reads the body and whether it is borrowed from ONE
// snapshot: a live re-read landing in between does not make the borrowed body
// look live, so a silent capability is still confirmed against the server.
func TestServesCapabilityReadsBodyAndOriginTogether(t *testing.T) {
	isolateUserCache(t)
	t.Setenv(ContextCacheTTLEnv, "")
	_, srv := newCountingContextServer(t, contextJSON("prj_a", "issues.list"))
	target := Target{BaseURL: mustParseURL(t, srv.URL), ExpectProjectID: "prj_a"}
	newContextCache(target).Store(wire.AnonymousCredentialIdentity, apigen.ContextResponse{
		ApiVersion: "v0", ProjectId: "prj_a", Capabilities: []string{"issues.list", wire.CapDeleteContainmentCascade},
	})
	conn, err := DialWith(target, nil, DialOptions{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	conn.UseContextCache(newContextCache(target))
	s := New(target, &racingConn{Conn: conn}, nil)
	served, err := s.servesCapability(t.Context(), wire.CapDeleteContainmentCascade, toChooseRoute)
	if err != nil || served {
		t.Errorf("servesCapability = %v, %v; want the live false, not the borrowed true", served, err)
	}
}

// The policy probe answers from a borrowed context but does not refresh the
// policy cache from it, so the two caches' TTLs never stack.
func TestThePolicyCacheStoresOnlyLiveAnswers(t *testing.T) {
	s, cs := borrowingStore(t, []string{"issues.list", wire.CapExternalDependencies}, "issues.list")
	s.policy = newPolicyCache(s.target)
	if s.policy == nil {
		t.Fatal("setup: no policy cache")
	}
	enforced, err := s.ServerEnforcesExternalDependencyPolicy(t.Context())
	if err != nil || !enforced {
		t.Fatalf("probe = %v, %v; want the borrowed answer", enforced, err)
	}
	if _, ok := s.policy.load(); ok {
		t.Error("a borrowed answer refreshed the policy cache")
	}
	if _, err := s.liveSnapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if enforced, err = s.ServerEnforcesExternalDependencyPolicy(t.Context()); err != nil || enforced {
		t.Fatalf("probe after a live read = %v, %v; want the live false", enforced, err)
	}
	if got, ok := s.policy.load(); !ok || got {
		t.Errorf("policy cache = %v, %v; want the live false stored", got, ok)
	}
	if cs.count() != 1 {
		t.Errorf("context reads = %d, want 1", cs.count())
	}
}

// A 401 refresh during the context read means the body was fetched by a
// credential other than the one resolved before the read; it is not stored
// under the old one, so a later process still holding the revoked token asks
// the server rather than borrowing what the new token fetched.
func TestAContextReadAcrossATokenRefreshIsNotCached(t *testing.T) {
	clearCredentialEnvironment(t)
	isolateUserCache(t)
	t.Setenv(ContextCacheTTLEnv, "")
	var mu sync.Mutex
	var seen []string
	var host string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+auth)
		mu.Unlock()
		if auth == "Bearer synthetic-t1" {
			// t1 is revoked; the credential source now hands out t2.
			_ = os.Setenv(TokenEnv, host+"=synthetic-t2")
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"status":401,"code":"unauthorized"}`)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == wire.PathContext {
			_, _ = io.WriteString(w, contextJSON("prj_a", "issues.list"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	target := Target{BaseURL: mustParseURL(t, srv.URL), ExpectProjectID: "prj_a"}
	host = target.BaseURL.Hostname()
	t.Setenv(TokenEnv, host+"=synthetic-t1")
	open := func() *Store {
		conn, err := DialWith(target, NewBearerProvider(target.BaseURL), DialOptions{HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("DialWith: %v", err)
		}
		conn.UseContextCache(newContextCache(target))
		return New(target, conn, nil)
	}
	if _, err := open().snapshot(t.Context()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	mu.Lock()
	first := append([]string(nil), seen...)
	seen = nil
	mu.Unlock()
	if len(first) != 2 {
		t.Fatalf("first process requests = %q, want the 401 and the retry", first)
	}
	// A process still holding the revoked t1 must not borrow the body t2
	// fetched (stored under t1's identity it would be): it asks the server,
	// which turns t1 away again.
	t.Setenv(TokenEnv, host+"=synthetic-t1")
	if _, err := open().snapshot(t.Context()); err != nil {
		t.Fatalf("snapshot 2: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 || !strings.Contains(seen[0], "Bearer synthetic-t1") {
		t.Errorf("t1 process requests = %q, want the server asked with t1, not a borrowed body", seen)
	}
}

// The batch-get route chosen from a borrowed copy that answers 404 is
// confirmed live, like the other three routes (TestA404OnABorrowedRouteIsConfirmedLive).
func TestA404OnABorrowedBatchGetIsConfirmedLive(t *testing.T) {
	batchGet, _ := wire.CapabilityFor(wire.OpBatchGetIssues)
	s, cs := borrowingStore(t, []string{"issues.list", "issues.get", batchGet}, "issues.list", "issues.get")
	g, err := s.BatchGetter()
	if err != nil {
		t.Fatal(err)
	}
	_, err = g.GetMany(t.Context(), issueops.GetManyRequest{IDs: []string{"bd-1"}})
	wantCapabilityRefusal(t, err, batchGet)
	wantOneLiveRead(t, s, cs)
}

// Pruning is throttled (one directory scan per contextCachePruneEvery, by
// any process) and caps the entry count, oldest first.
func TestContextCachePruneIsThrottledAndCapped(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "http-context")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := 0; i < contextCacheMaxEntries+5; i++ {
		p := filepath.Join(dir, fmt.Sprintf("e%04d.json", i))
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		mod := now.Add(-time.Hour + time.Duration(i)*time.Second)
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		entries, _ := os.ReadDir(dir)
		n := 0
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				n++
			}
		}
		return n
	}
	testContextCache(t, dir, "prj_a", now).Store("bearer:one", apigen.ContextResponse{})
	if n := count(); n != contextCacheMaxEntries {
		t.Fatalf("entries after a prune = %d, want the cap %d", n, contextCacheMaxEntries)
	}
	if _, err := os.Stat(filepath.Join(dir, "e0000.json")); !os.IsNotExist(err) {
		t.Error("the oldest entry survived the cap")
	}
	if _, err := os.Stat(testContextCache(t, dir, "prj_a", now).path("bearer:one")); err != nil {
		t.Errorf("the fresh entry was pruned: %v", err)
	}

	// Within the throttle window a store does not scan.
	stale := filepath.Join(dir, "stale.json")
	if err := os.WriteFile(stale, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-2 * contextCacheMaxAge)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	testContextCache(t, dir, "prj_a", now.Add(time.Minute)).Store("bearer:two", apigen.ContextResponse{})
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("a store within the throttle window pruned: %v", err)
	}
	testContextCache(t, dir, "prj_a", now.Add(contextCachePruneEvery+time.Minute)).Store("bearer:three", apigen.ContextResponse{})
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a store after the throttle window did not prune: %v", err)
	}
}

// pruneDirWithAStaleEntry is a cache directory holding one entry nobody has
// refreshed for longer than contextCacheMaxAge.
func pruneDirWithAStaleEntry(t *testing.T, now time.Time) (dir, stale string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "http-context")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale = filepath.Join(dir, "stale.json")
	if err := os.WriteFile(stale, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-2 * contextCacheMaxAge)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	return dir, stale
}

// A prune stamp dated in the future (a clock stepped back) does not throttle
// the prune, and is rewritten to now.
func TestAFuturePruneStampDoesNotThrottle(t *testing.T) {
	now := time.Now()
	dir, stale := pruneDirWithAStaleEntry(t, now)
	stamp := filepath.Join(dir, contextCachePruneStamp)
	if err := os.WriteFile(stamp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	future := now.Add(24 * time.Hour)
	if err := os.Chtimes(stamp, future, future); err != nil {
		t.Fatal(err)
	}
	testContextCache(t, dir, "prj_a", now).Store("bearer:one", apigen.ContextResponse{})
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a stamp dated in the future throttled the prune (stale entry: %v)", err)
	}
	info, err := os.Lstat(stamp)
	if err != nil {
		t.Fatal(err)
	}
	if d := info.ModTime().Sub(now); d > time.Second || d < -time.Second {
		t.Errorf("stamp mtime = %v, want it rewritten to now", info.ModTime())
	}
}

// Only a regular file at the stamp path throttles the prune.
func TestANonRegularPruneStampDoesNotThrottle(t *testing.T) {
	now := time.Now()
	dir, stale := pruneDirWithAStaleEntry(t, now)
	stamp := filepath.Join(dir, contextCachePruneStamp)
	if err := os.Mkdir(stamp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stamp, now, now); err != nil {
		t.Fatal(err)
	}
	testContextCache(t, dir, "prj_a", now).Store("bearer:one", apigen.ContextResponse{})
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a fresh directory at the stamp path throttled the prune (stale entry: %v)", err)
	}
}

// A temp file a store left behind (it died between create and rename) is
// pruned once it is as old as a stale entry, and never counts toward the cap;
// a fresh one, which may be a store in progress, is left alone.
func TestContextCachePrunesLeftoverTempFiles(t *testing.T) {
	now := time.Now()
	dir, _ := pruneDirWithAStaleEntry(t, now)
	leftover := filepath.Join(dir, ".~abc.json.123")
	inProgress := filepath.Join(dir, ".~def.json.456")
	for _, p := range []string{leftover, inProgress} {
		if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := now.Add(-2 * contextCacheMaxAge)
	if err := os.Chtimes(leftover, old, old); err != nil {
		t.Fatal(err)
	}
	testContextCache(t, dir, "prj_a", now).Store("bearer:one", apigen.ContextResponse{})
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Errorf("a day-old leftover temp file survived the prune: %v", err)
	}
	if _, err := os.Stat(inProgress); err != nil {
		t.Errorf("a fresh temp file was pruned: %v", err)
	}
}

// The duration knobs share one parser.
func TestParseDurationKnob(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
		bad  bool
	}{
		{"", 7 * time.Second, false},
		{"off", 0, false},
		{" OFF ", 0, false},
		{"0", 0, false},
		{"30", 30 * time.Second, false},
		{"2m", 2 * time.Minute, false},
		{"-1s", 0, true},
		{"soon", 0, true},
	} {
		got, err := parseDurationKnob(tc.raw, 7*time.Second)
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("parseDurationKnob(%q) = %v, %v; want %v, bad=%v", tc.raw, got, err, tc.want, tc.bad)
		}
	}
}
