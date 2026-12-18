package httpapi

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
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
			// it, so only its challenge carries the code.
			want := []string{challengeNoCode, `Bearer realm="beads", scope="beads", error="invalid_token"`}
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
}
