package httpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/creds"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// The canary tokens are never real credentials.
const (
	rerunT1 = "canary-rerun-t1"
	rerunT2 = "canary-rerun-t2"
)

// counterCommand is a token command that counts its runs in a file and
// prints first on the first run, then on every later one. Each test gets its
// own file, and so its own command string and its own process-wide cache
// entry.
func counterCommand(t *testing.T, first, then string) (command string, runs func() int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the counter fixture is a POSIX sh script")
	}
	counter := filepath.Join(t.TempDir(), "runs")
	q := "'" + strings.ReplaceAll(counter, "'", `'\''`) + "'"
	command = fmt.Sprintf(`n=$(cat %s 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > %s; if [ "$n" -eq 1 ]; then printf %s; else printf %s; fi`, q, q, first, then)
	return command, func() int {
		raw, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		return n
	}
}

// rerunServer refuses T1 with a Bearer challenge and accepts T2.
type rerunServer struct {
	mu   sync.Mutex
	seen []string
	// t1Gate, when set, holds every T1 request until n of them have arrived,
	// so a burst is refused on the same token.
	t1Gate *gate
}

type gate struct {
	n       int
	arrived atomic.Int64
	open    chan struct{}
}

func (s *rerunServer) handler(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	s.mu.Lock()
	s.seen = append(s.seen, auth)
	s.mu.Unlock()
	if auth != "Bearer "+rerunT2 {
		if g := s.t1Gate; g != nil && auth == "Bearer "+rerunT1 {
			if g.arrived.Add(1) == int64(g.n) {
				close(g.open)
			}
			select {
			case <-g.open:
			case <-time.After(10 * time.Second):
			}
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token"`)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"status":401,"code":"unauthenticated","detail":"missing or invalid bearer token","request_id":"r"}`)
		return
	}
	_, _ = io.WriteString(w, `{"has_more":false,"items":[]}`)
}

func (s *rerunServer) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

func newRerunClient(t *testing.T, srv *rerunServer, command string) *wire.Client {
	t.Helper()
	clearCredentialEnvironment(t)
	ts := httptest.NewServer(http.HandlerFunc(srv.handler))
	t.Cleanup(ts.Close)
	t.Setenv(TokenCommandEnv, "127.0.0.1="+command)
	base := mustParseURL(t, ts.URL)
	c, err := wire.New(base, NewBearerProvider(base), wire.Options{HTTPClient: ts.Client()})
	if err != nil {
		t.Fatalf("wire.New: %v", err)
	}
	return c
}

func listIssuesRequest() wire.Request {
	return wire.Request{Op: wire.OpListIssues, Method: http.MethodGet, Path: wire.PathIssues}
}

func TestA401RerunsTheTokenCommandAndRetriesOnceWithTheNewToken(t *testing.T) {
	command, runs := counterCommand(t, rerunT1, rerunT2)
	srv := &rerunServer{}
	c := newRerunClient(t, srv, command)

	if err := c.Do(context.Background(), listIssuesRequest(), &struct{}{}); err != nil {
		t.Fatalf("Do: %v", err)
	}
	got := srv.sent()
	if len(got) != 2 || got[0] != "Bearer "+rerunT1 || got[1] != "Bearer "+rerunT2 {
		t.Fatalf("server saw %d requests %v; want T1 refused then exactly one retry with T2", len(got), redactAll(got))
	}
	if n := runs(); n != 2 {
		t.Errorf("token command ran %d times, want 2 (the first mint and the 401 re-mint)", n)
	}
}

func TestATokenCommandThatPrintsTheSameTokenAgainIsNotRetried(t *testing.T) {
	command, runs := counterCommand(t, rerunT1, rerunT1)
	srv := &rerunServer{}
	c := newRerunClient(t, srv, command)

	err := c.Do(context.Background(), listIssuesRequest(), &struct{}{})
	if !errors.Is(err, wire.ErrUnauthenticated) {
		t.Fatalf("err = %v, want the 401 to surface", err)
	}
	if got := srv.sent(); len(got) != 1 {
		t.Errorf("server saw %d requests, want 1: the same token is not sent twice", len(got))
	}
	if n := runs(); n != 2 {
		t.Errorf("token command ran %d times, want 2: the 401 re-runs it once", n)
	}
	if strings.Contains(err.Error(), rerunT1) {
		t.Errorf("the token leaked into the error: %v", err)
	}
	if !strings.Contains(err.Error(), "credential from "+TokenCommandEnv) {
		t.Errorf("the 401 does not name the token command: %v", err)
	}
}

func TestEightConcurrent401sOnOneTokenRerunTheCommandOnce(t *testing.T) {
	const burst = 8
	command, runs := counterCommand(t, rerunT1, rerunT2)
	srv := &rerunServer{t1Gate: &gate{n: burst, open: make(chan struct{})}}
	c := newRerunClient(t, srv, command)

	var wg sync.WaitGroup
	errs := make(chan error, burst)
	for range burst {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- c.Do(context.Background(), listIssuesRequest(), &struct{}{})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("Do: %v", err)
		}
	}
	if n := runs(); n != 2 {
		t.Errorf("token command ran %d times, want exactly 2 for a burst refused on one token", n)
	}
	var t1, t2 int
	for _, a := range srv.sent() {
		switch a {
		case "Bearer " + rerunT1:
			t1++
		case "Bearer " + rerunT2:
			t2++
		}
	}
	if t1 != burst || t2 != burst {
		t.Errorf("server saw %d T1 and %d T2 requests, want %d of each", t1, t2, burst)
	}
}

// TestRefreshChallengeLeavesAnotherTokensCacheAlone: a refusal of a token the
// command did not print (here, one it has since replaced) drops nothing.
func TestRefreshChallengeLeavesAnotherTokensCacheAlone(t *testing.T) {
	command, runs := counterCommand(t, rerunT1, rerunT2)
	clearCredentialEnvironment(t)
	t.Setenv(TokenCommandEnv, "127.0.0.1="+command)
	p := NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080"))
	if got := authorizeWith(t, p); got != "Bearer "+rerunT1 {
		t.Fatalf("Authorization = %q", redact(got))
	}
	retry, err := p.RefreshChallenge(context.Background(), wire.RefreshInfo{Refused: "Bearer canary-some-older-token"})
	if err != nil {
		t.Fatal(err)
	}
	if !retry {
		t.Error("the current token differs from the refused one, so the request is worth its retry")
	}
	if n := runs(); n != 1 {
		t.Errorf("token command ran %d times, want 1: a stale refusal drops nothing", n)
	}
}

func redact(s string) string {
	if strings.HasPrefix(s, "Bearer ") {
		return "Bearer <redacted>"
	}
	return s
}

func redactAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = redact(s)
	}
	return out
}

type challengeRecorder struct {
	infos    []wire.RefreshInfo
	refreshN int
}

func (r *challengeRecorder) Authorize(context.Context, *http.Request) error { return nil }
func (r *challengeRecorder) Refresh(context.Context) (bool, error) {
	r.refreshN++
	return false, nil
}
func (r *challengeRecorder) RefreshChallenge(_ context.Context, info wire.RefreshInfo) (bool, error) {
	r.infos = append(r.infos, info)
	return true, nil
}

// TestTheInsecureGuardForwardsRefreshChallenge: the plaintext guard wraps the
// provider on an allowed-by-nobody http dial, and must not hide the
// challenge half from the wire client.
func TestTheInsecureGuardForwardsRefreshChallenge(t *testing.T) {
	inner := &challengeRecorder{}
	var cp CredentialProvider = &insecureCredentialGuard{inner: inner}
	cr, ok := cp.(wire.ChallengeRefresher)
	if !ok {
		t.Fatal("the guard does not implement wire.ChallengeRefresher")
	}
	retry, err := cr.RefreshChallenge(context.Background(), wire.RefreshInfo{Refused: "Bearer canary-guard"})
	if err != nil || !retry || len(inner.infos) != 1 || inner.infos[0].Refused != "Bearer canary-guard" {
		t.Fatalf("RefreshChallenge = %v, %v, infos %d; want it forwarded", retry, err, len(inner.infos))
	}

	// An inner provider without the challenge half still gets Refresh.
	plain := &insecureCredentialGuard{inner: noopProvider{}}
	if _, err := plain.RefreshChallenge(context.Background(), wire.RefreshInfo{}); err != nil {
		t.Fatalf("RefreshChallenge over a plain provider: %v", err)
	}
}

// TestAFailedReMintDoesNotResendTheRefusedToken: when the re-run command
// fails, the provider forgets the refused token, so the next request runs the
// ladder again instead of sending what the server just refused.
func TestAFailedReMintDoesNotResendTheRefusedToken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the counter fixture is a POSIX sh script")
	}
	counter := filepath.Join(t.TempDir(), "runs")
	q := "'" + strings.ReplaceAll(counter, "'", `'\''`) + "'"
	command := fmt.Sprintf(`n=$(cat %s 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > %s; if [ "$n" -eq 1 ]; then printf %s; else exit 3; fi`, q, q, rerunT1)
	clearCredentialEnvironment(t)
	t.Setenv(TokenCommandEnv, "127.0.0.1="+command)
	p := NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080"))
	if got := authorizeWith(t, p); got != "Bearer "+rerunT1 {
		t.Fatalf("Authorization = %q", redact(got))
	}
	if _, err := p.RefreshChallenge(context.Background(), wire.RefreshInfo{Refused: "Bearer " + rerunT1}); err == nil {
		t.Fatal("a failing re-mint reported no error")
	}
	got, err := authorizeRerun(t, p)
	if got == "Bearer "+rerunT1 {
		t.Fatal("the refused token was sent again after a failed re-mint")
	}
	if err == nil {
		t.Error("the next request did not run the ladder again (the command still fails)")
	}
}

// TestAStaleRefusalKeepsTheHeldTokenWhenTheReMintFails: a late 401 for an
// older token, after another request already re-minted, must not throw away
// the newer token the server never refused just because the helper now fails:
// the next request still sends it, as #8910's proactive refresh would.
func TestAStaleRefusalKeepsTheHeldTokenWhenTheReMintFails(t *testing.T) {
	clearCredentialEnvironment(t)
	helper := tokenCommandFromFile(t)
	p := NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080"))
	helper.write(rerunT1, time.Hour)
	if got := authorizeWith(t, p); got != "Bearer "+rerunT1 {
		t.Fatalf("Authorization = %q", redact(got))
	}
	// T2 is valid but inside creds.ExpirySkew, so the command's cache entry
	// for it has already lapsed and the next resolve runs the helper.
	helper.write(rerunT2, creds.ExpirySkew-2*time.Second)
	if retry, err := p.RefreshChallenge(context.Background(), wire.RefreshInfo{Refused: "Bearer " + rerunT1}); err != nil || !retry {
		t.Fatalf("RefreshChallenge(T1) = %v, %v; want a retry with T2", retry, err)
	}
	helper.fail()
	if _, err := p.RefreshChallenge(context.Background(), wire.RefreshInfo{Refused: "Bearer " + rerunT1}); err == nil {
		t.Fatal("a failing re-mint reported no error")
	}
	got, err := authorizeRerun(t, p)
	if err != nil || got != "Bearer "+rerunT2 {
		t.Fatalf("Authorize after a stale refusal = %q, %v; want the held T2, which the server never refused", redact(got), err)
	}
}

// TestSeparateProvidersReMintOnce: eight clients, each with its own
// provider, refused on one token re-run the shared command once between them.
func TestSeparateProvidersReMintOnce(t *testing.T) {
	command, runs := counterCommand(t, rerunT1, rerunT2)
	clearCredentialEnvironment(t)
	t.Setenv(TokenCommandEnv, "127.0.0.1="+command)
	const n = 8
	providers := make([]*BearerProvider, n)
	for i := range providers {
		providers[i] = NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080"))
		if got := authorizeWith(t, providers[i]); got != "Bearer "+rerunT1 {
			t.Fatalf("Authorization = %q", redact(got))
		}
	}
	var wg sync.WaitGroup
	for _, p := range providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			retry, err := p.RefreshChallenge(context.Background(), wire.RefreshInfo{Refused: "Bearer " + rerunT1})
			if err != nil || !retry {
				t.Errorf("RefreshChallenge = %v, %v; want a retry", retry, err)
			}
		}()
	}
	wg.Wait()
	if got := runs(); got != 2 {
		t.Errorf("token command ran %d times, want 2", got)
	}
}

func TestTheDefaultLadderGivesTheHint(t *testing.T) {
	p := NewBearerProvider(mustParseURL(t, "http://127.0.0.1:8080"))
	if p.UnauthenticatedHint() != wire.UnauthenticatedHint {
		t.Errorf("BearerProvider hint = %q", p.UnauthenticatedHint())
	}
	g := &insecureCredentialGuard{inner: p}
	if g.UnauthenticatedHint() != wire.UnauthenticatedHint {
		t.Error("the plaintext guard hides the default ladder's hint")
	}
	if (&insecureCredentialGuard{inner: noopProvider{}}).UnauthenticatedHint() != "" {
		t.Error("the plaintext guard invents a hint for a provider that gives none")
	}
}

func authorizeRerun(t *testing.T, p *BearerProvider) (string, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/v0/beads/context", nil)
	if err != nil {
		t.Fatal(err)
	}
	err = p.Authorize(context.Background(), req)
	return req.Header.Get("Authorization"), err
}
