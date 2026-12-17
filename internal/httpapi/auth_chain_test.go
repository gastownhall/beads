package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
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
	header    string // CredentialCarrier: a header it reads, if any
	reloadErr error  // ReloadReporter: handed out on the next ReloadError
	calls     atomic.Int32
}

func (f *fakeAuth) Authenticate(r *http.Request) (Principal, error) {
	f.calls.Add(1)
	if f.refuse != "" {
		return Principal{}, &AuthRefusal{Reason: f.refuse}
	}
	if f.accept != "" && r.Header.Get("Authorization") == "Bearer "+f.accept {
		return f.principal, nil
	}
	return Principal{}, ErrNotMine
}

func (f *fakeAuth) Challenge() Challenge { return Challenge{Scheme: "Fake"} }
func (f *fakeAuth) Label() string        { return f.label }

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
// onto not-mine (no Bearer credential at all) and refusal (a Bearer credential,
// presented and bad), and an acceptance is a static-bearer principal that names
// nobody.
func TestTokenFileAuthAsAuthenticator(t *testing.T) {
	auth, _, _ := newAuthForTest(t, chainCanary+"\n")
	for _, tc := range []struct {
		name       string
		header     http.Header
		wantNotMe  bool
		wantRefuse string
	}{
		{"no header", nil, true, ""},
		{"blank header", http.Header{"Authorization": {"   "}}, true, ""},
		{"wrong scheme", http.Header{"Authorization": {"Basic cHc6cHc="}}, true, ""},
		{"scheme only", http.Header{"Authorization": {"Bearer"}}, false, "malformed"},
		{"empty token", http.Header{"Authorization": {"Bearer   "}}, false, "malformed"},
		{"lowercase scheme, empty token", http.Header{"Authorization": {"bearer "}}, false, "malformed"},
		{"unknown token", bearer("not-the-token"), false, "unknown_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := auth.Authenticate(requestWith(tc.header))
			if p.Method != "" {
				t.Errorf("principal = %+v on a non-acceptance", p)
			}
			if tc.wantNotMe {
				if !errors.Is(err, ErrNotMine) {
					t.Fatalf("err = %v, want ErrNotMine", err)
				}
				return
			}
			var refusal *AuthRefusal
			if !errors.As(err, &refusal) || refusal.Reason != tc.wantRefuse {
				t.Fatalf("err = %v, want refusal %q", err, tc.wantRefuse)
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
	if got := auth.Challenge().String(); got != "Bearer" {
		t.Errorf("Challenge() = %q, want the bare Bearer v0 sends today", got)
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

	if resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer("unknown")); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unknown token: status = %d, want 401", resp.StatusCode)
	}
	if extra.calls.Load() != 0 {
		t.Error("a Bearer token the file refused fell through to a later member")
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
		if got := resp.Header.Get("WWW-Authenticate"); got != "" {
			t.Errorf("WWW-Authenticate = %q on a 400", got)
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
		if !strings.Contains(line, id) || !strings.Contains(line, path) {
			t.Errorf("auth_reload_error does not carry %s and the path:\n%s", id, line)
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
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("no credential = %d %q, want 401 Bearer", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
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
	} {
		if got := tc.c.String(); got != tc.want {
			t.Errorf("String() = %q, want %q", got, tc.want)
		}
	}
}
