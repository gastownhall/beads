package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests pin the authenticator chain. The token file's own behavior, and
// every response a token-file-only server gives, are pinned by the existing
// auth tests in auth_test.go, server_test.go and bdp_serve_test.go, which the
// chain leaves unchanged.

const chainCanary = "canary-chain-secret-7f3e"

// fakeAuth is a scripted chain member. It accepts the Bearer token it is
// given, says not-mine to anything else (or refuses, when refuse is set), and
// counts the calls it gets.
type fakeAuth struct {
	label     string
	accept    string // the Bearer token it accepts; "" accepts nothing
	principal Principal
	refuse    string // when set, every request is refused with this reason
	code      string // the refusal's RFC 6750 code, with refuse
	challenge []Challenge
	header    string // CredentialCarrier: a header it reads, if any
	reloadErr error  // ReloadReporter: handed out on the next ReloadError
	calls     atomic.Int32
}

func (f *fakeAuth) Authenticate(r *http.Request) (Principal, error) {
	f.calls.Add(1)
	if f.refuse != "" {
		return Principal{}, &AuthRefusal{Reason: f.refuse, Code: f.code}
	}
	if f.accept != "" && r.Header.Get("Authorization") == "Bearer "+f.accept {
		return f.principal, nil
	}
	return Principal{}, ErrNotMine
}

func (f *fakeAuth) Challenge() []Challenge {
	if f.challenge != nil {
		return f.challenge
	}
	return []Challenge{{Scheme: "Fake"}}
}
func (f *fakeAuth) Label() string { return f.label }

type fakeCarrierAuth struct{ *fakeAuth }

func (f fakeCarrierAuth) CredentialHeader() string { return f.header }

type fakeReloadAuth struct{ *fakeAuth }

func (f fakeReloadAuth) ReloadError() error {
	err := f.reloadErr
	f.reloadErr = nil
	return err
}

var (
	_ Authenticator  = (*TokenFileAuth)(nil)
	_ ReloadReporter = (*TokenFileAuth)(nil)
)

func requestWith(header http.Header) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/v0/beads/ready", nil)
	for k, vs := range header {
		r.Header[k] = vs
	}
	return r
}

// TestTokenFileAuthAsAuthenticator: the token file's three refusal reasons map
// onto not-mine (no Bearer credential, or a Bearer token the file does not
// hold, which a later member may still accept) and refusal (a Bearer scheme
// with no token at all), and an acceptance is a static-bearer principal that
// names nobody.
func TestTokenFileAuthAsAuthenticator(t *testing.T) {
	auth, _, _ := newAuthForTest(t, chainCanary+"\n")
	for _, tc := range []struct {
		name       string
		header     http.Header
		wantNotMe  string // the not-mine reason, when not-mine
		wantRefuse string
	}{
		{"no header", nil, "missing", ""},
		{"blank header", http.Header{"Authorization": {"   "}}, "missing", ""},
		{"wrong scheme", http.Header{"Authorization": {"Basic cHc6cHc="}}, "malformed", ""},
		{"unknown token", bearer("not-the-token"), "unknown_token", ""},
		{"scheme only", http.Header{"Authorization": {"Bearer"}}, "", "malformed"},
		{"empty token", http.Header{"Authorization": {"Bearer   "}}, "", "malformed"},
		{"lowercase scheme, empty token", http.Header{"Authorization": {"bearer "}}, "", "malformed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := auth.Authenticate(requestWith(tc.header))
			if p.Method != "" {
				t.Errorf("principal = %+v on a non-acceptance", p)
			}
			if tc.wantNotMe != "" {
				var nm notMine
				if !errors.Is(err, ErrNotMine) || !errors.As(err, &nm) || nm.reason != tc.wantNotMe {
					t.Fatalf("err = %v, want ErrNotMine with reason %q", err, tc.wantNotMe)
				}
				return
			}
			var refusal *AuthRefusal
			if !errors.As(err, &refusal) || refusal.Reason != tc.wantRefuse {
				t.Fatalf("err = %v, want refusal %q", err, tc.wantRefuse)
			}
			if refusal.Code != "invalid_request" {
				t.Errorf("refusal code = %q, want RFC 6750 invalid_request", refusal.Code)
			}
			if errors.Is(err, ErrNotMine) {
				t.Error("a refusal is also ErrNotMine: the chain would fall through past it")
			}
		})
	}

	p, err := auth.Authenticate(requestWith(bearer(chainCanary)))
	if err != nil {
		t.Fatalf("Authenticate(good token): %v", err)
	}
	if p.Method != MethodStaticBearer || p.Subject != "" || p.Basis != "" {
		t.Errorf("principal = %+v, want static-bearer with no subject and no basis", p)
	}
	if got := auth.Challenge(); len(got) != 1 || got[0].String() != "Bearer" {
		t.Errorf("Challenge() = %v, want one bare Bearer (the server adds the realm)", got)
	}
}

// TestTokenFileAuthLabelHoldsNoSecret: the label names the file and never any
// line of it.
func TestTokenFileAuthLabelHoldsNoSecret(t *testing.T) {
	auth, path, _ := newAuthForTest(t, chainCanary+"\nsecond-"+chainCanary+"\n")
	label := auth.Label()
	if strings.Contains(label, chainCanary) {
		t.Fatalf("Label() = %q holds a token", label)
	}
	if label != "bearer ("+path+")" {
		t.Errorf("Label() = %q, want the startup line's bearer (%s)", label, path)
	}
}

// TestTokenFileAuthReportsReloadErrorsOnce: a reload error Authenticate hit is
// handed out once through ReloadReporter, and the last-good set stays in force.
func TestTokenFileAuthReportsReloadErrorsOnce(t *testing.T) {
	auth, path, clock := newAuthForTest(t, chainCanary+"\n")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	clock.advance(2 * time.Second)

	if _, err := auth.Authenticate(requestWith(bearer(chainCanary))); err != nil {
		t.Fatalf("the last-good set stopped accepting after a failed reload: %v", err)
	}
	err := auth.ReloadError()
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("ReloadError() = %v, want the reload failure naming %s", err, path)
	}
	if strings.Contains(err.Error(), chainCanary) {
		t.Errorf("the reload error holds a token: %v", err)
	}
	if again := auth.ReloadError(); again != nil {
		t.Errorf("second ReloadError() = %v, want nil: each failure is reported once", again)
	}
}

// TestChainFirstAcceptanceWins: members are asked in order, not-mine moves on,
// the first acceptance answers, and no later member is asked.
func TestChainFirstAcceptanceWins(t *testing.T) {
	first := &fakeAuth{label: "first"}
	second := &fakeAuth{label: "second", accept: chainCanary,
		principal: Principal{Method: "jwt", Subject: "alice@example.com"}}
	third := &fakeAuth{label: "third", accept: chainCanary,
		principal: Principal{Method: "edge-assertion", Subject: "mallory"}}
	ts := newTestServer(t, Config{Authenticators: []Authenticator{first, second, third}})

	resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if first.calls.Load() != 1 || second.calls.Load() != 1 || third.calls.Load() != 0 {
		t.Errorf("calls = %d,%d,%d, want 1,1,0", first.calls.Load(), second.calls.Load(), third.calls.Load())
	}
	line := findLogLine(t, ts.stderr.String(), "event=request ")
	if !strings.Contains(line, "auth_method=jwt") || !strings.Contains(line, "auth_subject=alice@example.com") {
		t.Errorf("the request line does not name the principal:\n%s", line)
	}
	if strings.Contains(ts.stderr.String(), chainCanary) {
		t.Errorf("the server log records the credential:\n%s", ts.stderr.String())
	}
}

// TestChainRefusalIsFinal: a member that refuses a presented credential ends
// the walk with a 401, even when a later member would have accepted.
func TestChainRefusalIsFinal(t *testing.T) {
	refuser := &fakeAuth{label: "refuser", refuse: "expired"}
	acceptor := &fakeAuth{label: "acceptor", accept: chainCanary, principal: Principal{Method: "jwt"}}
	ts := newTestServer(t, Config{Authenticators: []Authenticator{refuser, acceptor}})

	resp := ts.do(t, http.MethodGet, "/v0/beads/ready", bearer(chainCanary))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if acceptor.calls.Load() != 0 {
		t.Error("the chain fell through past a refusal to a later member")
	}
	if body := decodeBody(t, resp); body["code"] != string(CodeUnauthenticated) {
		t.Errorf("code = %v, want unauthenticated", body["code"])
	}
	line := findLogLine(t, ts.stderr.String(), "event=auth_refused")
	if !strings.Contains(line, "reason=expired") {
		t.Errorf("auth_refused does not carry the member's reason:\n%s", line)
	}
}

// TestChainNotMineEverywhereIsRefused: when no member claims the request, it is
// refused with the first member's not-mine reason — the token file's
// "missing"/"malformed", as before the chain — or "missing" by default.
func TestChainNotMineEverywhereIsRefused(t *testing.T) {
	t.Run("token file first", func(t *testing.T) {
		ts := newTestServer(t, Config{
			Auth:           authTokenFile(t, chainCanary),
			Authenticators: []Authenticator{&fakeAuth{label: "other"}},
		})
		for header, want := range map[string]string{"": "missing", "Basic cHc6cHc=": "malformed"} {
			h := http.Header{}
			if header != "" {
				h.Set("Authorization", header)
			}
			ts.stderr.mu.Lock()
			ts.stderr.b.Reset()
			ts.stderr.mu.Unlock()
			if resp := ts.do(t, http.MethodGet, "/v0/beads/ready", h); resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("Authorization %q: status = %d, want 401", header, resp.StatusCode)
			}
			if line := findLogLine(t, ts.stderr.String(), "event=auth_refused"); !strings.Contains(line, "reason="+want) {
				t.Errorf("Authorization %q: reason is not %s:\n%s", header, want, line)
			}
		}
	})
	t.Run("plain ErrNotMine members", func(t *testing.T) {
		ts := newTestServer(t, Config{Authenticators: []Authenticator{&fakeAuth{label: "a"}, &fakeAuth{label: "b"}}})
		if resp := ts.do(t, http.MethodGet, "/v0/beads/ready", nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
		if line := findLogLine(t, ts.stderr.String(), "event=auth_refused"); !strings.Contains(line, "reason=missing") {
			t.Errorf("reason is not missing:\n%s", line)
		}
	})
}

// TestChainAuthIsAlwaysTheFirstMember: Config.Auth is asked before every
// Config.Authenticators member, so a token from the file is a static-bearer
// acceptance and a refused one never reaches the extras.
func TestChainAuthIsAlwaysTheFirstMember(t *testing.T) {
	extra := &fakeAuth{label: "extra", accept: chainCanary, principal: Principal{Method: "jwt", Subject: "x"}}
	ts := newTestServer(t, Config{Auth: authTokenFile(t, chainCanary), Authenticators: []Authenticator{extra}})

	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary)); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if extra.calls.Load() != 0 {
		t.Error("an extra member was asked before Config.Auth")
	}
	if line := findLogLine(t, ts.stderr.String(), "event=request "); !strings.Contains(line, "auth_method=static-bearer") {
		t.Errorf("the request line does not name static-bearer:\n%s", line)
	}

	// A Bearer credential the file refuses outright (no token) never reaches
	// the extras.
	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", http.Header{"Authorization": {"Bearer "}}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("empty Bearer token: status = %d, want 401", resp.StatusCode)
	}
	if extra.calls.Load() != 0 {
		t.Error("a Bearer credential the file refused fell through to a later member")
	}

	// The startup line's auth field lists the chain by label, file first.
	if got, want := ts.authLabel(), "bearer ("+ts.auth.path+"), extra"; got != want {
		t.Errorf("authLabel() = %q, want %q", got, want)
	}
}

// TestStaticBearerPrincipalReachesTheRequestLog: on a token-file-only server,
// an accepted request's line names the method and no subject (a shared secret
// names nobody), and a refused one names neither.
func TestStaticBearerPrincipalReachesTheRequestLog(t *testing.T) {
	ts := newTestServer(t, Config{Auth: authTokenFile(t, chainCanary)})
	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary)); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	line := findLogLine(t, ts.stderr.String(), "event=request ")
	if !strings.Contains(line, "auth_method=static-bearer") || strings.Contains(line, "auth_subject=") {
		t.Errorf("request line = %s, want auth_method=static-bearer and no auth_subject", line)
	}
	if strings.Contains(ts.stderr.String(), chainCanary) {
		t.Errorf("the server log records the credential:\n%s", ts.stderr.String())
	}

	ts.stderr.mu.Lock()
	ts.stderr.b.Reset()
	ts.stderr.mu.Unlock()
	ts.do(t, http.MethodGet, "/v0/beads/context", bearer("wrong"))
	if line := findLogLine(t, ts.stderr.String(), "event=request "); strings.Contains(line, "auth_method=") {
		t.Errorf("a refused request's line names a method:\n%s", line)
	}
}

// TestAmbiguityRuleNeedsMoreThanOneMember: two credential carriers are refused
// 400 ambiguous_credential only when the chain has a choice to make. A
// token-file-only server reads the first Authorization value, as it always has.
func TestAmbiguityRuleNeedsMoreThanOneMember(t *testing.T) {
	twoAuthorizations := http.Header{"Authorization": {"Bearer " + chainCanary, "Bearer other"}}

	t.Run("single member: unchanged", func(t *testing.T) {
		ts := newTestServer(t, Config{Auth: authTokenFile(t, chainCanary)})
		if resp := ts.do(t, http.MethodGet, "/v0/beads/context", twoAuthorizations); resp.StatusCode != http.StatusOK {
			t.Errorf("status = %d, want 200: the first Authorization value is the credential", resp.StatusCode)
		}
		if strings.Contains(ts.stderr.String(), "ambiguous_credential") {
			t.Errorf("a single-member server applied the ambiguity rule:\n%s", ts.stderr.String())
		}
	})

	t.Run("two members, two Authorization fields", func(t *testing.T) {
		extra := &fakeAuth{label: "extra"}
		ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Auth: authTokenFile(t, chainCanary), Authenticators: []Authenticator{extra}})
		resp := ts.do(t, http.MethodGet, "/v0/beads/context", twoAuthorizations)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.StatusCode)
		}
		// RFC 6750 §3.1: invalid_request, on every member's challenge.
		if got, want := resp.Header.Values("WWW-Authenticate"), []string{`Bearer realm="beads", error="invalid_request"`, `Fake realm="beads", error="invalid_request"`}; !slices.Equal(got, want) {
			t.Errorf("WWW-Authenticate = %q on the 400, want %q", got, want)
		}
		raw := decodeBody(t, resp)
		if raw["code"] != string(CodeInvalidArgument) || raw["reason"] != string(ReasonAmbiguousCredential) || raw["param"] != "Authorization" {
			t.Errorf("problem = %v, want invalid_argument / ambiguous_credential / Authorization", raw)
		}
		if extra.calls.Load() != 0 {
			t.Error("an ambiguous request reached a member")
		}
		line := findLogLine(t, ts.stderr.String(), "event=auth_refused")
		if !strings.Contains(line, "reason=ambiguous_credential") {
			t.Errorf("auth_refused reason is not ambiguous_credential:\n%s", line)
		}
		if strings.Contains(ts.stderr.String(), chainCanary) {
			t.Errorf("the server log records the credential:\n%s", ts.stderr.String())
		}

		req, _ := http.NewRequest(http.MethodGet, ts.base+BDPMountPath+"/", nil)
		req.Header["Authorization"] = twoAuthorizations["Authorization"]
		bresp, err := ts.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bresp.Body.Close() })
		if bresp.StatusCode != http.StatusBadRequest {
			t.Fatalf("BDP status = %d, want 400", bresp.StatusCode)
		}
		if got, want := bresp.Header.Values("WWW-Authenticate"), []string{`Bearer realm="beads", error="invalid_request"`, `Fake realm="beads", error="invalid_request"`}; !slices.Equal(got, want) {
			t.Errorf("BDP WWW-Authenticate = %q on the 400, want %q", got, want)
		}
		if body := decodeBody(t, bresp); body["code"] != "malformed-request" || !strings.Contains(body["detail"].(string), "ambiguous_credential") {
			t.Errorf("BDP problem = %v, want malformed-request naming ambiguous_credential", body)
		}
	})

	t.Run("two members, two carrier headers", func(t *testing.T) {
		edge := fakeCarrierAuth{&fakeAuth{label: "edge", header: "X-Edge-Assertion"}}
		ts := newTestServer(t, Config{Auth: authTokenFile(t, chainCanary), Authenticators: []Authenticator{edge}})
		h := bearer(chainCanary)
		h.Set("X-Edge-Assertion", "assertion")
		if resp := ts.do(t, http.MethodGet, "/v0/beads/context", h); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", resp.StatusCode)
		}
		if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary)); resp.StatusCode != http.StatusOK {
			t.Errorf("one carrier: status = %d, want 200", resp.StatusCode)
		}
	})
}

// TestChainReloadErrorsReachTheEvent: a reload failure still becomes an
// auth_reload_error event on the request that hit it, for the token file and
// for any member that implements ReloadReporter, and the request is still
// answered from the last-good material.
func TestChainReloadErrorsReachTheEvent(t *testing.T) {
	t.Run("token file", func(t *testing.T) {
		auth, path, clock := newAuthForTest(t, chainCanary+"\n")
		ts := newTestServer(t, Config{Auth: auth})
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		clock.advance(2 * time.Second)
		if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary)); resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 from the last-good set", resp.StatusCode)
		}
		line := findLogLine(t, ts.stderr.String(), "event=auth_reload_error")
		reqLine := findLogLine(t, ts.stderr.String(), "event=request ")
		id := strings.Fields(reqLine[strings.Index(reqLine, "request_id="):])[0]
		// The error value holds spaces, so the event writes it strconv.Quote'd:
		// look for the path in that form, or a Windows path (or any TMPDIR with
		// a backslash) never matches because its backslashes are doubled.
		quotedPath := strconv.Quote(path)
		quotedPath = quotedPath[1 : len(quotedPath)-1]
		if !strings.Contains(line, id) || !strings.Contains(line, quotedPath) {
			t.Errorf("auth_reload_error does not carry %s and the path %s:\n%s", id, quotedPath, line)
		}
		if auth.ReloadError() != nil {
			t.Error("the server's chain left the error pending on the ReloadReporter as well: it would be reported twice")
		}
	})
	t.Run("ReloadReporter member", func(t *testing.T) {
		member := fakeReloadAuth{&fakeAuth{label: "reloading", accept: chainCanary,
			principal: Principal{Method: "jwt"}, reloadErr: errors.New("jwks fetch failed")}}
		ts := newTestServer(t, Config{Authenticators: []Authenticator{member}})
		if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary)); resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		line := findLogLine(t, ts.stderr.String(), "event=auth_reload_error")
		if !strings.Contains(line, `"jwks fetch failed"`) {
			t.Errorf("auth_reload_error = %s", line)
		}
	})
}

// TestAuthenticatorsAloneGuardTheSurface: a server whose only member is in
// Config.Authenticators authenticates every route but liveness, and its 401
// is the v0 one.
func TestAuthenticatorsAloneGuardTheSurface(t *testing.T) {
	ts := newTestServer(t, Config{Authenticators: []Authenticator{&fakeAuth{label: "only", accept: chainCanary, principal: Principal{Method: "jwt"}}}})
	if resp := ts.get(t, "/healthz"); resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz = %d, want 200", resp.StatusCode)
	}
	resp := ts.do(t, http.MethodGet, "/v0/beads/context", nil)
	if got := resp.Header.Values("WWW-Authenticate"); resp.StatusCode != http.StatusUnauthorized || !slices.Equal(got, []string{`Fake realm="beads"`}) {
		t.Errorf("no credential = %d %q, want 401 with the member's challenge", resp.StatusCode, got)
	}
	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary)); resp.StatusCode != http.StatusOK {
		t.Errorf("accepted credential = %d, want 200", resp.StatusCode)
	}
}

// TestListenRefusesANilAuthenticator: a nil member would panic on the first
// request; Listen says so instead.
func TestListenRefusesANilAuthenticator(t *testing.T) {
	_, err := Listen(Config{Addr: "127.0.0.1:0", Provider: &fakeProvider{}, Authenticators: []Authenticator{nil}})
	if err == nil || !strings.Contains(err.Error(), "Authenticators[0] is nil") {
		t.Fatalf("Listen = %v, want the nil-member refusal", err)
	}
}

// TestValidateAuthPostureTakesAnyAuthenticator: the posture rule asks whether
// the server authenticates at all, not whether it has a token file.
func TestValidateAuthPostureTakesAnyAuthenticator(t *testing.T) {
	if err := ValidateAuthPosture(true, true, false); err != nil {
		t.Errorf("non-loopback with an authenticator: %v", err)
	}
	if err := ValidateAuthPosture(true, false, false); err == nil {
		t.Error("non-loopback with no authenticator was allowed")
	}
}

// TestChallengeString renders RFC 9110 challenges, quoting param values.
func TestChallengeString(t *testing.T) {
	for _, tc := range []struct {
		c    Challenge
		want string
	}{
		{Challenge{Scheme: "Bearer"}, "Bearer"},
		{Challenge{Scheme: "Bearer", Params: []ChallengeParam{{"realm", "beads"}}}, `Bearer realm="beads"`},
		{Challenge{Scheme: "Bearer", Params: []ChallengeParam{{"realm", `a"b\c`}, {"error", "invalid_token"}}}, `Bearer realm="a\"b\\c", error="invalid_token"`},
		// Control characters (CR/LF above all) never reach the header, and a
		// scheme or name keeps only token characters.
		{Challenge{Scheme: "Bearer\r\n", Params: []ChallengeParam{{"re alm", "be\r\nads\x00\x7f\u009b"}}}, `Bearer realm="beads"`},
	} {
		if got := tc.c.String(); got != tc.want {
			t.Errorf("String() = %q, want %q", got, tc.want)
		}
	}
}

// TestChainPlainErrorMemberRefuses: a member that returns an error that is
// neither ErrNotMine nor *AuthRefusal (its key set is unreachable, say)
// refuses; the request never falls through to a later member.
func TestChainPlainErrorMemberRefuses(t *testing.T) {
	broken := &erroringAuth{fakeAuth: &fakeAuth{label: "broken"}, err: errors.New("jwks unreachable")}
	later := &fakeAuth{label: "later", accept: chainCanary, principal: Principal{Method: "jwt"}}
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Authenticators: []Authenticator{broken, later}})

	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary)); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("v0 status = %d, want 401", resp.StatusCode)
	}
	if status, _, _ := ts.bdpDo(t, http.MethodGet, BDPMountPath+"/", chainCanary); status != http.StatusUnauthorized {
		t.Errorf("BDP status = %d, want 401", status)
	}
	if later.calls.Load() != 0 {
		t.Errorf("a plain error fell through to the next member (%d calls)", later.calls.Load())
	}
	if line := findLogLine(t, ts.stderr.String(), "event=auth_refused"); !strings.Contains(line, "reason=error") {
		t.Errorf("auth_refused reason is not error:\n%s", line)
	}
	if strings.Contains(ts.stderr.String(), "jwks unreachable") {
		t.Errorf("a member's error text reached the refusal log:\n%s", ts.stderr.String())
	}
}

type erroringAuth struct {
	*fakeAuth
	err error
}

func (e *erroringAuth) Authenticate(*http.Request) (Principal, error) {
	e.calls.Add(1)
	return Principal{}, e.err
}

// TestChainExtrasOnlyGuardsBDP: a server whose only member is in
// Config.Authenticators guards every BDP mount, the pull stream included.
func TestChainExtrasOnlyGuardsBDP(t *testing.T) {
	only := &fakeAuth{label: "only", accept: chainCanary, principal: Principal{Method: "jwt"}}
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Authenticators: []Authenticator{only}})
	// The pull mount hands a valid request on to the guarded v0 route, so only
	// a request its own decoder would refuse (an unknown parameter) shows that
	// the mount checks the credential first, as every other BDP mount does.
	for _, path := range []string{"/", "/sys/capabilities", bdpChangesPath, bdpChangesPullPath, bdpChangesPullPath + "?bogus=1", "/no-such"} {
		status, _, body := ts.bdpDo(t, http.MethodGet, BDPMountPath+path, "")
		if status != http.StatusUnauthorized || body["code"] != "unauthenticated" {
			t.Errorf("GET %s with no credential = %d %v, want 401 unauthenticated", path, status, body["code"])
		}
	}
	if status, _, _ := ts.bdpDo(t, http.MethodGet, BDPMountPath+"/", chainCanary); status != http.StatusOK {
		t.Errorf("GET / with the accepted credential = %d, want 200", status)
	}
}

// TestChainJWTBehindTokenFile: with the token file first and a JWT-like member
// second, a Bearer token the file does not hold reaches the second member and
// is accepted there, a garbage token is refused with the file's
// unknown_token, and a token from the file never reaches the second member.
func TestChainJWTBehindTokenFile(t *testing.T) {
	const jwtToken = "eyJhbGciOiJFUzI1NiJ9.e30.canary-sig"
	jwt := &fakeAuth{label: "jwt", accept: jwtToken, principal: Principal{Method: "jwt", Subject: "alice"}}
	ts := newTestServer(t, Config{Auth: authTokenFile(t, chainCanary), Authenticators: []Authenticator{jwt}})

	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(jwtToken)); resp.StatusCode != http.StatusOK {
		t.Fatalf("JWT: status = %d, want 200 from the second member", resp.StatusCode)
	}
	if line := findLogLine(t, ts.stderr.String(), "event=request "); !strings.Contains(line, "auth_method=jwt auth_subject=alice") {
		t.Errorf("request line does not name the JWT principal:\n%s", line)
	}

	resetLog(ts)
	resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer("garbage"))
	if got, want := resp.Header.Values("WWW-Authenticate"), []string{`Bearer realm="beads", error="invalid_token"`, `Fake realm="beads"`}; resp.StatusCode != http.StatusUnauthorized || !slices.Equal(got, want) {
		t.Fatalf("garbage: %d %q, want 401 %q", resp.StatusCode, got, want)
	}
	if line := findLogLine(t, ts.stderr.String(), "event=auth_refused"); !strings.Contains(line, "reason=unknown_token") {
		t.Errorf("garbage token reason is not unknown_token:\n%s", line)
	}

	before := jwt.calls.Load()
	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary)); resp.StatusCode != http.StatusOK {
		t.Fatalf("file token: status = %d, want 200", resp.StatusCode)
	}
	if jwt.calls.Load() != before {
		t.Error("a token the file accepts was also shown to the second member")
	}
	for _, secret := range []string{jwtToken, chainCanary, "garbage"} {
		if strings.Contains(ts.stderr.String(), secret) {
			t.Errorf("the server log records the credential %q", secret)
		}
	}
}

func resetLog(ts *testServer) {
	ts.stderr.mu.Lock()
	ts.stderr.b.Reset()
	ts.stderr.mu.Unlock()
}

// scriptedAuth returns a fixed result.
type scriptedAuth struct {
	*fakeAuth
	p   Principal
	err error
}

func (s *scriptedAuth) Authenticate(*http.Request) (Principal, error) {
	s.calls.Add(1)
	return s.p, s.err
}

func scripted(p Principal, err error) *scriptedAuth {
	return &scriptedAuth{fakeAuth: &fakeAuth{label: "scripted"}, p: p, err: err}
}

// TestRunChainMembersThatBreakTheRules: what the chain makes of a member's
// result, whatever the member returns. A reason is logged only if it is a
// short lowercase token; nothing a member builds from the request reaches the
// log.
func TestRunChainMembersThatBreakTheRules(t *testing.T) {
	var nilRefusal *AuthRefusal
	for _, tc := range []struct {
		name        string
		chain       []Authenticator
		wantVerdict authVerdict
		wantReason  string
		wantMethod  string
		wantCode    string
	}{
		{"typed-nil refusal", []Authenticator{scripted(Principal{}, nilRefusal)}, authRefused, "error", "", ""},
		{"empty refusal reason", []Authenticator{scripted(Principal{}, &AuthRefusal{})}, authRefused, "error", "", ""},
		{"request text in a refusal reason", []Authenticator{scripted(Principal{}, &AuthRefusal{Reason: "bad token " + chainCanary})}, authRefused, "invalid_reason", "", ""},
		{"overlong refusal reason", []Authenticator{scripted(Principal{}, &AuthRefusal{Reason: strings.Repeat("a", 65)})}, authRefused, "invalid_reason", "", ""},
		{"refusal carries its code", []Authenticator{scripted(Principal{}, &AuthRefusal{Reason: "expired", Code: "invalid_token"})}, authRefused, "expired", "", "invalid_token"},
		{"request text in a not-mine reason", []Authenticator{scripted(Principal{}, NotMine("Bearer "+chainCanary))}, authUnclaimed, "invalid_reason", "", ""},
		{"wrapped refusal", []Authenticator{scripted(Principal{}, fmt.Errorf("wrapped: %w", &AuthRefusal{Reason: "expired"}))}, authRefused, "expired", "", ""},
		{"empty method", []Authenticator{scripted(Principal{}, nil)}, authAccepted, "", "unknown", ""},
		{"nobody claims it", []Authenticator{scripted(Principal{}, ErrNotMine), scripted(Principal{}, ErrNotMine)}, authUnclaimed, "missing", "", ""},
		{"first not-mine reason wins", []Authenticator{scripted(Principal{}, NotMine("unknown_token")), scripted(Principal{}, NotMine("no_assertion"))}, authUnclaimed, "unknown_token", "", ""},
		{"a reasonless not-mine leaves the reason to the next", []Authenticator{scripted(Principal{}, ErrNotMine), scripted(Principal{}, NotMine("no_assertion"))}, authUnclaimed, "no_assertion", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runChain(tc.chain, requestWith(bearer(chainCanary)), func(error) {})
			if res.verdict != tc.wantVerdict || res.reason != tc.wantReason || res.principal.Method != tc.wantMethod || res.code != tc.wantCode {
				t.Errorf("runChain = %+v, want verdict %d reason %q method %q code %q", res, tc.wantVerdict, tc.wantReason, tc.wantMethod, tc.wantCode)
			}
		})
	}
}

// TestChainContractBreakersOverHTTP: the same rules on a live server, where
// they become the auth_refused reason and the request line's auth_method.
func TestChainContractBreakersOverHTTP(t *testing.T) {
	var nilRefusal *AuthRefusal
	ts := newTestServer(t, Config{Authenticators: []Authenticator{scripted(Principal{}, nilRefusal)}})
	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary)); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("typed-nil refusal: status = %d, want 401", resp.StatusCode)
	}
	if line := findLogLine(t, ts.stderr.String(), "event=auth_refused"); !strings.Contains(line, "reason=error") {
		t.Errorf("typed-nil refusal reason:\n%s", line)
	}

	ts = newTestServer(t, Config{Authenticators: []Authenticator{scripted(Principal{}, &AuthRefusal{Reason: "bad " + chainCanary})}})
	ts.do(t, http.MethodGet, "/v0/beads/context", bearer("x"))
	if line := findLogLine(t, ts.stderr.String(), "event=auth_refused"); !strings.Contains(line, "reason=invalid_reason") {
		t.Errorf("request-derived reason:\n%s", line)
	}
	if strings.Contains(ts.stderr.String(), chainCanary) {
		t.Errorf("a member's reason put the canary on the log:\n%s", ts.stderr.String())
	}

	ts = newTestServer(t, Config{Authenticators: []Authenticator{scripted(Principal{}, nil)}})
	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("empty-method acceptance: status = %d, want 200", resp.StatusCode)
	}
	if line := findLogLine(t, ts.stderr.String(), "event=request "); !strings.Contains(line, "auth_method=unknown") {
		t.Errorf("empty method is not logged as unknown:\n%s", line)
	}
}

// TestListenRefusesATypedNilAuthenticator: a nil *TokenFileAuth in the
// interface is refused before the port is bound, not on the first request.
func TestListenRefusesATypedNilAuthenticator(t *testing.T) {
	var tf *TokenFileAuth
	_, err := Listen(Config{Addr: "127.0.0.1:0", Provider: &fakeProvider{}, Authenticators: []Authenticator{tf}})
	if err == nil || !strings.Contains(err.Error(), "Authenticators[0] is a nil *httpapi.TokenFileAuth") {
		t.Fatalf("Listen = %v, want the typed-nil refusal", err)
	}
}

// TestListenPostureCountsAuthenticators: Listen's posture check treats a
// Config.Authenticators member as an authenticator, so --insecure-no-auth
// beside one is the same contradiction as beside a token file. (Refused
// before any bind.)
func TestListenPostureCountsAuthenticators(t *testing.T) {
	srv, err := Listen(Config{
		Addr: "0.0.0.0:0", AllowNonLoopback: true, InsecureNoAuth: true, Provider: &fakeProvider{},
		Authenticators: []Authenticator{&fakeAuth{label: "only"}},
		Stdout:         &strings.Builder{}, Stderr: &lockedBuffer{},
	})
	if err == nil {
		_ = srv.listener.Close()
		t.Fatal("Listen accepted --insecure-no-auth beside a configured authenticator")
	}
	if !strings.Contains(err.Error(), "contradicts") {
		t.Errorf("Listen = %v, want the posture contradiction", err)
	}
}

// TestAmbiguityNamesTheRepeatedHeader: the 400 names the header that carried
// the second credential, not always Authorization.
func TestAmbiguityNamesTheRepeatedHeader(t *testing.T) {
	edge := fakeCarrierAuth{&fakeAuth{label: "edge", header: "x-edge-assertion"}}
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Auth: authTokenFile(t, chainCanary), Authenticators: []Authenticator{edge}})
	for _, tc := range []struct {
		name string
		h    http.Header
		want string
	}{
		{"two assertions", http.Header{"X-Edge-Assertion": {"a", "b"}}, "X-Edge-Assertion"},
		{"bearer and assertion", http.Header{"Authorization": {"Bearer " + chainCanary}, "X-Edge-Assertion": {"a"}}, "X-Edge-Assertion"},
		{"two bearers", http.Header{"Authorization": {"Bearer a", "Bearer b"}}, "Authorization"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := ts.do(t, http.MethodGet, "/v0/beads/context", tc.h)
			body := decodeBody(t, resp)
			if resp.StatusCode != http.StatusBadRequest || body["param"] != tc.want {
				t.Errorf("%d param=%v, want 400 param=%s", resp.StatusCode, body["param"], tc.want)
			}
		})
	}
}
