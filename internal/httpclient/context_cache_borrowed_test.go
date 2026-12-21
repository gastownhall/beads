package httpclient

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// These pin what a store does with a context it BORROWED from the
// cross-process cache: the decisions the borrowed copy is not trusted with
// cost exactly one live read, and then answer from the server.

// borrowingStore seeds the cache with what an earlier process read (cached),
// points a fresh store at a server that now publishes live, and checks the
// store really borrowed the seed.
func borrowingStore(t *testing.T, cached []string, live ...string) (*Store, *countingContextServer) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv(ContextCacheTTLEnv, "")
	cs, srv := newCountingContextServer(t, contextJSON("prj_a", live...))
	target := Target{BaseURL: mustParseURL(t, srv.URL), ExpectProjectID: "prj_a"}
	newContextCache(target).Store(wire.AnonymousCredentialIdentity, apigen.ContextResponse{
		ApiVersion: "v0", ProjectId: "prj_a", Capabilities: cached,
	})
	s := storeWithContextCache(t, srv, target)
	if _, err := s.snapshot(t.Context()); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if !s.snapshotBorrowed() || cs.count() != 0 {
		t.Fatalf("setup: borrowed=%v reads=%d, want the cached copy and no read", s.snapshotBorrowed(), cs.count())
	}
	return s, cs
}

func contextJSON(projectID string, capabilities ...string) string {
	quoted := make([]string, 0, len(capabilities))
	for _, c := range capabilities {
		quoted = append(quoted, `"`+c+`"`)
	}
	return `{"api_version":"v0","project_id":"` + projectID + `","capabilities":[` + strings.Join(quoted, ",") + `]}`
}

func wantOneLiveRead(t *testing.T, s *Store, cs *countingContextServer) {
	t.Helper()
	if n := cs.count(); n != 1 {
		t.Errorf("context reads = %d, want exactly 1", n)
	}
	if s.snapshotBorrowed() {
		t.Error("the store still answers from the borrowed copy after the live read")
	}
}

func wantCapabilityRefusal(t *testing.T, err error, token string) {
	t.Helper()
	var unsup *storage.ErrUnsupported
	if !errors.As(err, &unsup) || unsup.Capability != token {
		t.Errorf("err = %v, want the capability refusal for %s", err, token)
	}
}

// A silent capability the borrowed copy advertises but the server (rolled
// back) does not: the store reads the server and takes the old server's
// guard, never the copy's word.
func TestABorrowedSilentCapabilityIsConfirmedLive(t *testing.T) {
	silent := []string{"issues.list", wire.CapDeleteContainmentCascade, wire.CapIssuesCreateDefaultPriority, wire.CapSweepRetainedTypes}

	t.Run("delete cascade", func(t *testing.T) {
		s, cs := borrowingStore(t, silent, "issues.list")
		err := (&httpDeleter{store: s}).refuseAWideCascade(t.Context())
		wantCapabilityRefusal(t, err, wire.CapDeleteContainmentCascade)
		wantOneLiveRead(t, s, cs)
	})
	t.Run("create default priority", func(t *testing.T) {
		s, cs := borrowingStore(t, silent, "issues.list")
		var priority *int
		if err := s.pinCreateDefaultPriority(t.Context(), &priority); err != nil {
			t.Fatal(err)
		}
		if priority == nil || *priority != issueops.DefaultCreatePriority {
			t.Errorf("priority = %v, want the client-pinned default", priority)
		}
		wantOneLiveRead(t, s, cs)
	})
	t.Run("sweep retained types", func(t *testing.T) {
		s, cs := borrowingStore(t, silent, "issues.list")
		_, err := (&httpSweeper{store: s}).refuseUnservedSweep(t.Context(), apigen.Durable, issueops.SweepRequest{})
		// The live server lacks the token, so the plain sweep goes on to the
		// client's own guard, whose settings read this stand-in server 404s.
		if err == nil || !strings.Contains(err.Error(), issueops.SettingKeyTypesRetained) {
			t.Errorf("err = %v, want the unguarded-plain-sweep check to run", err)
		}
		wantOneLiveRead(t, s, cs)
	})
	t.Run("a live server that does advertise it", func(t *testing.T) {
		s, cs := borrowingStore(t, silent, silent...)
		if err := (&httpDeleter{store: s}).refuseAWideCascade(t.Context()); err != nil {
			t.Errorf("cascade refused: %v", err)
		}
		var priority *int
		if err := s.pinCreateDefaultPriority(t.Context(), &priority); err != nil || priority != nil {
			t.Errorf("priority = %v, %v; want it left to the server", priority, err)
		}
		wantOneLiveRead(t, s, cs)
	})
}

// A capability the borrowed copy lacks but the server (upgraded) has: every
// store refusal reads the server first and allows.
func TestABorrowedAbsenceIsConfirmedLiveBeforeARefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		token string
		check func(*Store) error
	}{
		"requireCapabilityBeforeDial": {wire.CapIssuesCreateGates, func(s *Store) error {
			return s.requireCapabilityBeforeDial(t.Context(), wire.OpCreateIssue, wire.CapIssuesCreateGates)
		}},
		"count scope": {wire.CapCountScope, func(s *Store) error {
			return httpCounter{store: s}.refuseUnservedScope(t.Context(), "Counter.Count", issueops.CountRequest{ParentID: "bd-1"})
		}},
		"delete cascade": {wire.CapDeleteContainmentCascade, func(s *Store) error {
			return (&httpDeleter{store: s}).refuseAWideCascade(t.Context())
		}},
		"sweep limit": {wire.CapSweepLimit, func(s *Store) error {
			_, err := (&httpSweeper{store: s}).refuseUnservedSweep(t.Context(), apigen.Durable, issueops.SweepRequest{Limit: 5})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			live := []string{"issues.list", tc.token}
			if tc.token == wire.CapSweepLimit {
				live = append(live, wire.CapSweepRetainedTypes)
			}
			s, cs := borrowingStore(t, []string{"issues.list"}, live...)
			if err := tc.check(s); err != nil {
				t.Errorf("refused from the borrowed copy: %v", err)
			}
			wantOneLiveRead(t, s, cs)
		})
	}
}

// A route chosen because the borrowed copy advertised it, on a server rolled
// back to one without it, answers 404: the store reads the server once and
// returns the capability refusal, not a "not found".
func TestA404OnABorrowedRouteIsConfirmedLive(t *testing.T) {
	advance, _ := wire.CapabilityFor(wire.OpAdvanceMolecule)
	claimNext, _ := wire.CapabilityFor(wire.OpClaimNextIssue)
	batchClose, _ := wire.CapabilityFor(wire.OpBatchCloseIssues)
	borrowed := []string{"issues.list", "issues.get", "issues.close", advance, claimNext, batchClose}

	t.Run("advance", func(t *testing.T) {
		s, cs := borrowingStore(t, borrowed, "issues.list")
		m, err := s.MoleculeStepper()
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Advance(t.Context(), issueops.AdvanceRequest{ClosedStepID: "bd-1", Actor: "tester"})
		wantCapabilityRefusal(t, err, advance)
		wantOneLiveRead(t, s, cs)
	})
	t.Run("claim next", func(t *testing.T) {
		s, cs := borrowingStore(t, borrowed, "issues.list")
		r, err := s.ReadyClaimer()
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.ClaimNext(t.Context(), issueops.ClaimNextRequest{Actor: "tester"})
		wantCapabilityRefusal(t, err, claimNext)
		wantOneLiveRead(t, s, cs)
	})
	t.Run("batch close", func(t *testing.T) {
		s, cs := borrowingStore(t, borrowed, "issues.list")
		b, err := s.BatchCloser()
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.CloseBatch(t.Context(), issueops.CloseBatchRequest{Actor: "tester", Items: []issueops.BatchCloseItem{{IssueID: "bd-1"}}})
		wantCapabilityRefusal(t, err, batchClose)
		wantOneLiveRead(t, s, cs)
	})
	t.Run("a live 404 is an ordinary not found", func(t *testing.T) {
		s, cs := borrowingStore(t, borrowed, borrowed...)
		m, err := s.MoleculeStepper()
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Advance(t.Context(), issueops.AdvanceRequest{ClosedStepID: "bd-1", Actor: "tester"})
		var unsup *storage.ErrUnsupported
		if err == nil || errors.As(err, &unsup) {
			t.Errorf("err = %v, want the server's own not found", err)
		}
		wantOneLiveRead(t, s, cs)
	})
}

// The identity a handshake resolved is the one its entry is dropped under,
// even after the provider has rotated to another token.
func TestInvalidationUsesTheIdentityTheHandshakeRecorded(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv(ContextCacheTTLEnv, "")
	cs, srv := newCountingContextServer(t, contextJSON("prj_a", "issues.list"))
	u := mustParseURL(t, srv.URL)
	target := Target{BaseURL: u, ExpectProjectID: "prj_a"}
	t.Setenv(TokenCommandEnv, "")
	t.Setenv(TokenEnv, u.Hostname()+"=synthetic-token-one")
	mk := func() (*Store, *BearerProvider) {
		p := NewBearerProvider(u)
		conn, err := DialWith(target, p, DialOptions{HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		conn.UseContextCache(newContextCache(target))
		return New(target, conn, nil), p
	}
	first, _ := mk()
	if _, err := first.snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	second, p2 := mk()
	if _, err := second.snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if cs.count() != 1 || !second.snapshotBorrowed() {
		t.Fatalf("setup: reads=%d borrowed=%v, want one read and the second store borrowing", cs.count(), second.snapshotBorrowed())
	}
	t.Setenv(TokenEnv, u.Hostname()+"=synthetic-token-two")
	if _, err := p2.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = second.unsupportedCapability("Deleter.Delete", "x")

	t.Setenv(TokenEnv, u.Hostname()+"=synthetic-token-one")
	third, _ := mk()
	if _, err := third.snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if cs.count() != 2 {
		t.Errorf("context reads = %d, want 2 (the borrowed entry was dropped under the identity it was read with)", cs.count())
	}
}

// An entry is only served for the URL and project it was written for, even
// when it sits at the path another target's key names.
func TestAContextEntryIsServedOnlyForItsOwnURLAndProject(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "http-context")
	now := time.Now()
	written := testContextCache(t, dir, "prj_a", now)
	written.Store("bearer:one", apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a"})
	raw, err := os.ReadFile(written.path("bearer:one"))
	if err != nil {
		t.Fatal(err)
	}
	for name, other := range map[string]*diskContextCache{
		"another url":     {dir: dir, url: "https://other.example.com", projectID: "prj_a", ttl: time.Minute, now: func() time.Time { return now }},
		"another project": {dir: dir, url: written.url, projectID: "prj_b", ttl: time.Minute, now: func() time.Time { return now }},
	} {
		if err := os.WriteFile(other.path("bearer:one"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := other.Load("bearer:one"); ok {
			t.Errorf("%s: an entry written for %s/%s was served", name, written.url, written.projectID)
		}
	}
}

// The wire protocol is part of the key: a v0 and a BDP client of one URL never
// share an entry.
func TestTheContextCacheKeyCarriesTheProtocol(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "http-context")
	now := time.Now()
	v0 := testContextCache(t, dir, "prj_a", now)
	bdp := testContextCache(t, dir, "prj_a", now)
	bdp.protocol = string(wire.ProtocolBDP)
	if v0.path("bearer:one") == bdp.path("bearer:one") {
		t.Fatal("two protocols share one entry path")
	}
	v0.Store("bearer:one", apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a"})
	if _, ok := bdp.Load("bearer:one"); ok {
		t.Error("a BDP client was served a v0 client's entry")
	}
}

func TestTheContextCacheTTLIsCappedAndJittered(t *testing.T) {
	t.Setenv(ContextCacheTTLEnv, "1h")
	if got := contextCacheTTL(); got != MaxContextCacheTTL {
		t.Errorf("TTL 1h = %v, want the %v cap", got, MaxContextCacheTTL)
	}
	for u, want := range map[float64]time.Duration{0: 25500 * time.Millisecond, 0.5: 30 * time.Second} {
		if got := jitterContextCacheTTL(30*time.Second, u); got != want {
			t.Errorf("jitter(30s, %v) = %v, want %v", u, got, want)
		}
	}
	if got := jitterContextCacheTTL(30*time.Second, 0.9999); got <= 34*time.Second || got > 34500*time.Millisecond {
		t.Errorf("jitter(30s, ~1) = %v, want just under 34.5s", got)
	}
	if got := jitterContextCacheTTL(MaxContextCacheTTL, 0.9999); got != MaxContextCacheTTL {
		t.Errorf("jitter at the cap = %v, want held to %v", got, MaxContextCacheTTL)
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv(ContextCacheTTLEnv, "")
	c := newContextCache(Target{BaseURL: mustParseURL(t, "https://example.com"), ExpectProjectID: "prj_a"})
	if c == nil || c.ttl < 25500*time.Millisecond || c.ttl > 34500*time.Millisecond {
		t.Errorf("default TTL with jitter = %+v, want within 15%% of 30s", c)
	}
	if c != nil && c.url != "https://example.com" {
		t.Errorf("url = %q", c.url)
	}
}
