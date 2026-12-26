package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests pin the WWW-Authenticate challenge bd serve sends with every
// refusal (RFC 6750 §3, RFC 9110 §11.6.1): on v0 and on BDP, a realm always,
// and an RFC 6750 §3.1 error code exactly when the request presented a
// credential the server could judge.

const (
	challengeNoCode     = `Bearer realm="beads"`
	challengeInvalidReq = `Bearer realm="beads", error="invalid_request"`
	challengeInvalidTok = `Bearer realm="beads", error="invalid_token"`
)

// TestEvery401CarriesTheChallengeV0AndBDP: on a token-file server, every 401
// on v0 and on every BDP mount (the pull stream included) carries the same
// challenge, chosen by what the request presented, and the body is the one it
// was before.
func TestEvery401CarriesTheChallengeV0AndBDP(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Auth: authTokenFile(t, chainCanary)})
	paths := []string{
		"/v0/beads/context",
		BDPMountPath + "/",
		BDPMountPath + "/sys/capabilities",
		BDPMountPath + bdpChangesPullPath,
		BDPMountPath + "/no-such",
	}
	for _, tc := range []struct {
		name   string
		header http.Header
		want   string
	}{
		{"no credential", nil, challengeNoCode},
		{"another scheme", http.Header{"Authorization": {"Basic " + chainCanary}}, challengeNoCode},
		{"scheme only", http.Header{"Authorization": {"Bearer"}}, challengeInvalidReq},
		{"blank token", http.Header{"Authorization": {"Bearer   "}}, challengeInvalidReq},
		{"unknown token", bearer("not-the-token"), challengeInvalidTok},
		{"lowercase scheme, unknown token", http.Header{"Authorization": {"bearer not-the-token"}}, challengeInvalidTok},
	} {
		for _, path := range paths {
			t.Run(tc.name+" "+path, func(t *testing.T) {
				resp := ts.do(t, http.MethodGet, path, tc.header)
				if resp.StatusCode != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401", resp.StatusCode)
				}
				if got := resp.Header.Values("WWW-Authenticate"); !slices.Equal(got, []string{tc.want}) {
					t.Errorf("WWW-Authenticate = %q, want %q", got, tc.want)
				}
				if got := resp.Header.Get("WWW-Authenticate"); strings.Contains(got, chainCanary) {
					t.Errorf("the challenge echoes the credential: %q", got)
				}
				body := decodeBody(t, resp)
				if body["code"] != "unauthenticated" {
					t.Errorf("code = %v, want unauthenticated (the body is unchanged)", body["code"])
				}
			})
		}
	}
}

// TestChallengeNamesEveryMember: with more than one member, the 401 carries
// every member's challenges in chain order, each with the realm, and the error
// code only on the challenges it is about.
func TestChallengeNamesEveryMember(t *testing.T) {
	t.Run("unclaimed bearer token", func(t *testing.T) {
		extra := &fakeAuth{label: "extra"}
		ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Auth: authTokenFile(t, chainCanary), Authenticators: []Authenticator{extra}})
		for _, path := range []string{"/v0/beads/context", BDPMountPath + "/"} {
			resp := ts.do(t, http.MethodGet, path, bearer("garbage"))
			want := []string{challengeInvalidTok, `Fake realm="beads"`}
			if got := resp.Header.Values("WWW-Authenticate"); resp.StatusCode != http.StatusUnauthorized || !slices.Equal(got, want) {
				t.Errorf("%s: %d %q, want 401 %q", path, resp.StatusCode, got, want)
			}
			resp = ts.do(t, http.MethodGet, path, nil)
			want = []string{challengeNoCode, `Fake realm="beads"`}
			if got := resp.Header.Values("WWW-Authenticate"); !slices.Equal(got, want) {
				t.Errorf("%s no credential: %q, want %q", path, got, want)
			}
		}
	})

	t.Run("a member refuses", func(t *testing.T) {
		jwt := &fakeAuth{label: "jwt", refuse: "expired", code: "invalid_token",
			challenge: []Challenge{{Scheme: "Bearer", Params: []ChallengeParam{{Name: "scope", Value: "beads"}}}}}
		ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Auth: authTokenFile(t, chainCanary), Authenticators: []Authenticator{jwt}})
		for _, path := range []string{"/v0/beads/context", BDPMountPath + "/"} {
			resp := ts.do(t, http.MethodGet, path, bearer("eyJ.e30.sig"))
			// The token file did not claim the token; the JWT member refused
			// it, so only its challenge carries the code, and that challenge
			// comes first: a client that reads only the first Bearer
			// challenge (bd's own does) sees the verdict.
			want := []string{`Bearer realm="beads", scope="beads", error="invalid_token"`, challengeNoCode}
			if got := resp.Header.Values("WWW-Authenticate"); resp.StatusCode != http.StatusUnauthorized || !slices.Equal(got, want) {
				t.Errorf("%s: %d %q, want 401 %q", path, resp.StatusCode, got, want)
			}
		}
	})

	t.Run("duplicates collapse", func(t *testing.T) {
		twin := &fakeAuth{label: "twin", challenge: []Challenge{{Scheme: "Bearer"}}}
		ts := newTestServer(t, Config{Auth: authTokenFile(t, chainCanary), Authenticators: []Authenticator{twin}})
		resp := ts.do(t, http.MethodGet, "/v0/beads/context", nil)
		if got := resp.Header.Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeNoCode}) {
			t.Errorf("WWW-Authenticate = %q, want one %q", got, challengeNoCode)
		}
	})

	t.Run("no member offers a challenge", func(t *testing.T) {
		mute := &fakeAuth{label: "mute", challenge: []Challenge{}}
		ts := newTestServer(t, Config{Authenticators: []Authenticator{mute}})
		resp := ts.do(t, http.MethodGet, "/v0/beads/context", nil)
		if got := resp.Header.Values("WWW-Authenticate"); resp.StatusCode != http.StatusUnauthorized || !slices.Equal(got, []string{challengeNoCode}) {
			t.Errorf("%d %q, want 401 %q: a 401 always carries a challenge", resp.StatusCode, got, challengeNoCode)
		}
	})
}

// TestChallengeIsSanitized: a member cannot move the realm, choose the error
// code outside its refusal, or put a header break or caller text on the wire.
func TestChallengeIsSanitized(t *testing.T) {
	evil := &fakeAuth{
		label:  "evil",
		refuse: "nope",
		code:   "invalid_token\"\r\nX-Injected: 1",
		challenge: []Challenge{{Scheme: "Bearer\r\nX-Injected: 1", Params: []ChallengeParam{
			{Name: "realm", Value: "elsewhere"},
			{Name: "error", Value: "insufficient_scope"},
			{Name: "scope", Value: "a\r\nX-Injected: 1"},
		}}},
	}
	ts := newTestServer(t, Config{Authenticators: []Authenticator{evil}})
	resp := ts.do(t, http.MethodGet, "/v0/beads/context", bearer(chainCanary))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if resp.Header.Get("X-Injected") != "" {
		t.Fatal("a member's challenge split the header")
	}
	want := []string{`BearerX-Injected1 realm="beads", scope="aX-Injected: 1"`}
	if got := resp.Header.Values("WWW-Authenticate"); !slices.Equal(got, want) {
		t.Errorf("WWW-Authenticate = %q, want %q", got, want)
	}
}

// TestChallengeValuesVerdicts pins challengeValues directly, including the
// acceptance (no challenge) and a refusal with no code.
func TestChallengeValuesVerdicts(t *testing.T) {
	auth, _, _ := newAuthForTest(t, chainCanary+"\n")
	chain := []Authenticator{auth}
	r := requestWith(bearer("x"))
	for _, tc := range []struct {
		name string
		res  authResult
		want []string
	}{
		{"accepted", authResult{verdict: authAccepted}, nil},
		{"refused, no code", authResult{verdict: authRefused, reason: "error"}, []string{challengeNoCode}},
		{"refused, invalid_request", authResult{verdict: authRefused, code: "invalid_request"}, []string{challengeInvalidReq}},
		{"refused by another member", authResult{verdict: authRefused, code: "invalid_token", by: 3}, []string{challengeNoCode}},
		{"unclaimed bearer", authResult{verdict: authUnclaimed}, []string{challengeInvalidTok}},
		{"ambiguous", authResult{verdict: authAmbiguous}, []string{challengeInvalidReq}},
	} {
		if got := challengeValues(chain, tc.res, r); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := challengeValues(chain, authResult{verdict: authUnclaimed}, requestWith(nil)); !slices.Equal(got, []string{challengeNoCode}) {
		t.Errorf("unclaimed with no credential: %q, want %q", got, challengeNoCode)
	}
}

// TestWriteDefaultsTheChallenge: a 401 written by any path that did not run
// the chain still carries the realm challenge, and one the chain set is kept.
func TestWriteDefaultsTheChallenge(t *testing.T) {
	rec := httptest.NewRecorder()
	Write(rec, newResult(CodeUnauthenticated, ""))
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeNoCode}) {
		t.Errorf("default = %q, want %q", got, challengeNoCode)
	}

	rec = httptest.NewRecorder()
	setChallenges(rec, []string{challengeInvalidTok})
	Write(rec, newResult(CodeUnauthenticated, ""))
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeInvalidTok}) {
		t.Errorf("chain's = %q, want %q kept", got, challengeInvalidTok)
	}

	rec = httptest.NewRecorder()
	Write(rec, newResult(CodeNotFound, ""))
	if got := rec.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("a 404 carries WWW-Authenticate %q", got)
	}

	// A 401 with a code of its own (a RequestContext hook's refusal) still
	// carries the challenge RFC 9110 requires, as the BDP doors' does.
	rec = httptest.NewRecorder()
	res := newResult(CodeUnauthenticated, "")
	res.Problem.Code = "caller_unknown"
	Write(rec, res)
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeNoCode}) {
		t.Errorf("a 401 with a custom code: %q, want %q", got, challengeNoCode)
	}
}

// TestChallengeValuesEdgeCases: a member's challenge whose scheme sanitizes to
// nothing is skipped, as is a param whose name does; error_description and
// error_uri go out only beside an error code; a credential-less scheme is not
// a presented credential; and the ambiguity 400 of a chain that offers no
// challenge still names invalid_request.
func TestChallengeValuesEdgeCases(t *testing.T) {
	r := requestWith(bearer("x"))
	mute := &fakeAuth{label: "mute", challenge: []Challenge{}}
	if got, want := challengeValues([]Authenticator{mute}, authResult{verdict: authAmbiguous}, r), []string{challengeInvalidReq}; !slices.Equal(got, want) {
		t.Errorf("ambiguous, no challenges: %q, want %q", got, want)
	}

	blank := &fakeAuth{label: "blank", challenge: []Challenge{{Scheme: "\r\n "}, {Scheme: "Bearer", Params: []ChallengeParam{{Name: "\r\n", Value: "x"}, {Name: "scope", Value: "beads"}}}}}
	if got, want := challengeValues([]Authenticator{blank}, authResult{verdict: authUnclaimed}, requestWith(nil)), []string{`Bearer realm="beads", scope="beads"`}; !slices.Equal(got, want) {
		t.Errorf("blank scheme and param name: %q, want %q", got, want)
	}

	described := &fakeAuth{label: "described", challenge: []Challenge{{Scheme: "Bearer", Params: []ChallengeParam{
		{Name: "error_description", Value: "token expired"},
		{Name: "Error_URI", Value: "https://example.com/e"},
	}}}}
	chain := []Authenticator{described}
	if got, want := challengeValues(chain, authResult{verdict: authUnclaimed}, requestWith(nil)), []string{challengeNoCode}; !slices.Equal(got, want) {
		t.Errorf("no code: %q, want %q (an error description with no error)", got, want)
	}
	if got, want := challengeValues(chain, authResult{verdict: authRefused, code: "invalid_token"}, r), []string{`Bearer realm="beads", error_description="token expired", Error_URI="https://example.com/e", error="invalid_token"`}; !slices.Equal(got, want) {
		t.Errorf("with code: %q, want %q", got, want)
	}

	fake := &fakeAuth{label: "fake"}
	if got, want := challengeValues([]Authenticator{fake}, authResult{verdict: authUnclaimed}, requestWith(http.Header{"Authorization": {"Fake"}})), []string{`Fake realm="beads"`}; !slices.Equal(got, want) {
		t.Errorf("scheme with no credential: %q, want %q", got, want)
	}
}

// TestFailBDPDefaultsTheChallengeOn401Only: a BDP 401 written by any path
// that did not set a challenge gets the default one; no other status gets
// one, and a challenge already set is kept.
func TestFailBDPDefaultsTheChallengeOn401Only(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth})
	req := httptest.NewRequest(http.MethodGet, BDPMountPath+"/", nil)

	rec := httptest.NewRecorder()
	ts.Server.failBDP(rec, req, "unauthenticated", "")
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeNoCode}) {
		t.Errorf("401 = %q, want %q", got, challengeNoCode)
	}

	rec = httptest.NewRecorder()
	setChallenges(rec, []string{challengeInvalidTok})
	ts.Server.failBDP(rec, req, "unauthenticated", "")
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeInvalidTok}) {
		t.Errorf("401 with a challenge set = %q, want it kept", got)
	}

	for _, code := range []string{"resource-not-found", "malformed-request"} {
		rec = httptest.NewRecorder()
		ts.Server.failBDP(rec, req, code, "")
		if got := rec.Header().Get("WWW-Authenticate"); got != "" {
			t.Errorf("%s carries WWW-Authenticate %q", code, got)
		}
	}
}

// doWithBody sends one request with a body and returns the response, its
// body read.
func doWithBody(t *testing.T, ts *testServer, method, path string, header http.Header, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, ts.base+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	for k, vs := range header {
		req.Header[k] = vs
	}
	resp, err := ts.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

// relayDoors are the BDP doors that relay an inner v0 answer, whose v0 route
// checks the credential again.
func relayDoors(token string) []struct {
	name, method, path, body string
	header                   http.Header
} {
	sse := bearer(token)
	sse.Set("Format", "sse")
	return []struct {
		name, method, path, body string
		header                   http.Header
	}{
		{"call", http.MethodPost, BDPMountPath + "/sys/packages/asbuilt/getContext/-/call", `{"arguments":[]}`, bearer(token)},
		{"pull page", http.MethodGet, BDPMountPath + bdpChangesPullPath + "?after=0", "", bearer(token)},
		{"pull sse", http.MethodGet, BDPMountPath + bdpChangesPullPath + "?after=0", "", sse},
	}
}

// alternatingAuth accepts the first check of each pair and refuses the
// second, so a BDP mount's own check passes and the inner v0 route's refuses.
type alternatingAuth struct{ n atomic.Int64 }

func (f *alternatingAuth) Authenticate(*http.Request) (Principal, error) {
	if f.n.Add(1)%2 == 1 {
		return Principal{Method: "alternating"}, nil
	}
	return Principal{}, &AuthRefusal{Reason: "alternating", Code: "invalid_token"}
}
func (f *alternatingAuth) Challenge() []Challenge { return []Challenge{{Scheme: "Bearer"}} }
func (f *alternatingAuth) Label() string          { return "alternating" }

// TestRelayedInnerRefusalCarriesTheChallenge: when the inner v0 check refuses
// after the BDP mount's check accepted, the relayed 401 carries the inner
// response's challenge.
func TestRelayedInnerRefusalCarriesTheChallenge(t *testing.T) {
	f := &alternatingAuth{}
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Authenticators: []Authenticator{f}})
	for _, d := range relayDoors("x") {
		f.n.Store(0)
		resp, raw := doWithBody(t, ts, d.method, d.path, d.header, d.body)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want the relayed 401\n%s", d.name, resp.StatusCode, raw)
		}
		if got := resp.Header.Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeInvalidTok}) {
			t.Errorf("%s: WWW-Authenticate = %q, want %q", d.name, got, challengeInvalidTok)
		}
	}
}

// TestTokenRotationBetweenChecksCarriesTheChallenge: the production member.
// The token file is rotated exactly when the inner v0 check reloads it, so the
// mount's check accepts the old token and the inner one does not hold it.
func TestTokenRotationBetweenChecksCarriesTheChallenge(t *testing.T) {
	const old = "canary-rotation-old"
	auth, path, _ := newAuthForTest(t, old+"\n")
	base := time.Unix(0, int64(time.Hour))
	var calls, rotateAt atomic.Int64
	// Every Verify reads the clock once, and each read is past the reload
	// gate, so every Verify reloads; the read numbered rotateAt rotates first.
	// The new token is longer so the reload sees a changed file whatever the
	// mtime granularity.
	auth.now = func() time.Time {
		n := calls.Add(1)
		if n == rotateAt.Load() {
			if err := os.WriteFile(path, []byte("canary-rotation-new-and-longer\n"), 0o600); err != nil {
				t.Error(err)
			}
		}
		return base.Add(time.Duration(n) * 1500 * time.Millisecond)
	}
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Auth: auth})
	for _, d := range relayDoors(old) {
		if err := os.WriteFile(path, []byte(old+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		rotateAt.Store(calls.Load() + 2) // this request's second check: the inner one
		resp, raw := doWithBody(t, ts, d.method, d.path, d.header, d.body)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want the relayed 401\n%s", d.name, resp.StatusCode, raw)
		}
		if got := resp.Header.Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeInvalidTok}) {
			t.Errorf("%s: WWW-Authenticate = %q, want %q", d.name, got, challengeInvalidTok)
		}
	}
}

// TestRelayChallenge pins the relay helper: the inner challenges on a 401,
// the default when there are none, nothing on any other status.
func TestRelayChallenge(t *testing.T) {
	rec := httptest.NewRecorder()
	relayChallenge(rec, http.StatusUnauthorized, http.Header{"Www-Authenticate": {challengeInvalidTok, `Fake realm="beads"`}})
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeInvalidTok, `Fake realm="beads"`}) {
		t.Errorf("inner = %q", got)
	}
	rec = httptest.NewRecorder()
	relayChallenge(rec, http.StatusUnauthorized, nil)
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, []string{challengeNoCode}) {
		t.Errorf("no inner = %q, want %q", got, challengeNoCode)
	}
	rec = httptest.NewRecorder()
	relayChallenge(rec, http.StatusNotFound, http.Header{"Www-Authenticate": {challengeInvalidTok}})
	if got := rec.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("404 = %q, want none", got)
	}
}
