package oauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// Canary values. None of them may ever appear in an error string, a String()
// or GoString() rendering, or a log record.
const (
	// The secret's form encoding, percent-decoding and squeezing all differ
	// from the raw form: '+', '%', a space and non-ASCII. Its byte length
	// (26) is not a multiple of 3, so padded and unpadded base64 differ, and
	// its base64 has a '/', so the std and url alphabets differ.
	canarySecret  = "CANARY+SEC%RET 7f3a9c-é?ÿé"
	canaryToken   = "CANARY-ACCESS-TOKEN-d41e"
	canaryRefresh = "CANARY-REFRESH-TOKEN-88b2"
	canaryIDToken = "CANARY-ID-TOKEN-5c0e"
)

// asRequest is what the test authorization server saw.
type asRequest struct {
	method      string
	path        string
	rawQuery    string
	auth        string
	contentType string
	accept      string
	body        string
	form        url.Values
}

// testAS is an httptest authorization server that records each request and
// answers with a configurable handler.
type testAS struct {
	srv  *httptest.Server
	hits atomic.Int32
	last atomic.Pointer[asRequest]
}

func newTestAS(t *testing.T, answer http.HandlerFunc) *testAS {
	t.Helper()
	as := &testAS{}
	as.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		as.hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		as.last.Store(&asRequest{
			method:      r.Method,
			path:        r.URL.Path,
			rawQuery:    r.URL.RawQuery,
			auth:        r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			accept:      r.Header.Get("Accept"),
			body:        string(body),
			form:        form,
		})
		answer(w, r)
	}))
	t.Cleanup(as.srv.Close)
	return as
}

func (as *testAS) endpoint(t *testing.T) *url.URL {
	t.Helper()
	u, err := url.Parse(as.srv.URL + "/oauth2/token")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	return u
}

func jsonAnswer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func okAnswer() http.HandlerFunc {
	return jsonAnswer(http.StatusOK, `{"access_token":"`+canaryToken+`","token_type":"Bearer","expires_in":90}`)
}

func basicRequest(ep *url.URL) TokenRequest {
	return TokenRequest{
		Endpoint:   ep,
		AuthMethod: AuthClientSecretBasic,
		ClientID:   "svc-ci-7",
		Secret:     []byte(canarySecret),
		Form:       url.Values{"grant_type": {"client_credentials"}},
	}
}

// assertNoCanary fails if any canary, or the Basic credential derived from
// the canary secret, appears in s.
func assertNoCanary(t *testing.T, what, s string) {
	t.Helper()
	forbidden := []string{
		base64.StdEncoding.EncodeToString([]byte(canarySecret)),
		base64.StdEncoding.EncodeToString([]byte("svc-ci-7:" + canarySecret)),
		base64.StdEncoding.EncodeToString([]byte("svc-ci-7:" + url.QueryEscape(canarySecret))),
		url.QueryEscape(canarySecret),
	}
	for _, c := range []string{canarySecret, canaryToken, canaryRefresh, canaryIDToken} {
		forbidden = append(forbidden,
			c,
			// Byte renderings: %v of a []byte and its hex forms.
			strings.TrimSuffix(fmt.Sprint([]byte(c)[:8]), "]"),
			fmt.Sprintf("%x", c[:8]),
			fmt.Sprintf("%X", c[:8]),
		)
	}
	for _, f := range forbidden {
		if strings.Contains(s, f) {
			t.Errorf("%s leaks a canary (%q): %s", what, f, s)
		}
	}
}

// assertErrorClean checks every rendering of err for canaries.
func assertErrorClean(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	assertNoCanary(t, "err.Error()", err.Error())
	assertNoCanary(t, "%v", fmt.Sprintf("%v", err))
	assertNoCanary(t, "%+v", fmt.Sprintf("%+v", err))
	assertNoCanary(t, "%#v", fmt.Sprintf("%#v", err))
	var e *Error
	if errors.As(err, &e) {
		assertNoCanary(t, "%#v of *Error", fmt.Sprintf("%#v", *e))
	}
}

func asError(t *testing.T, err error) *Error {
	t.Helper()
	if err == nil {
		t.Fatal("RequestToken succeeded, want an error")
	}
	assertErrorClean(t, err)
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("error %T (%v) is not an *oauth.Error", err, err)
	}
	return e
}

// TestBasicEncoding pins RFC 6749 §2.3.1: the client id and the secret are
// each application/x-www-form-urlencoded first, then joined with ':', then
// base64-encoded. The expected encoded forms are written out literally so a
// change of encoder cannot pass silently.
func TestBasicEncoding(t *testing.T) {
	cases := []struct {
		name               string
		id, secret         string
		wantID, wantSecret string
	}{
		{"plain", "svc-ci-7", "s3cr3t", "svc-ci-7", "s3cr3t"},
		{"colon", "a:b", "c:d", "a%3Ab", "c%3Ad"},
		{"percent", "100%", "%41", "100%25", "%2541"},
		{"plus", "a+b", "c+d", "a%2Bb", "c%2Bd"},
		{"space", "a b", "c d", "a+b", "c+d"},
		{"non-ascii", "clïent", "sécret€", "cl%C3%AFent", "s%C3%A9cret%E2%82%AC"},
		{"rfc6749 appendix B", " %&+£€", " %&+£€", "+%25%26%2B%C2%A3%E2%82%AC", "+%25%26%2B%C2%A3%E2%82%AC"},
		{"unreserved kept", "a-b_c.d~e", "A-B_C.D~E", "a-b_c.d~e", "A-B_C.D~E"},
		{"reserved escaped", "a/b?c=d&e*", "#@!$'()", "a%2Fb%3Fc%3Dd%26e%2A", "%23%40%21%24%27%28%29"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := newTestAS(t, okAnswer())
			req := basicRequest(as.endpoint(t))
			req.ClientID = tc.id
			req.Secret = []byte(tc.secret)
			if _, err := RequestToken(context.Background(), as.srv.Client(), req); err != nil {
				t.Fatalf("RequestToken: %v", err)
			}
			got := as.last.Load()
			want := "Basic " + base64.StdEncoding.EncodeToString([]byte(tc.wantID+":"+tc.wantSecret))
			if got.auth != want {
				t.Fatalf("Authorization = %q, want %q", got.auth, want)
			}
			// A conforming server recovers the originals by splitting at the
			// first ':' and form-decoding each half.
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(got.auth, "Basic "))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			encID, encSecret, ok := strings.Cut(string(raw), ":")
			if !ok {
				t.Fatal("no ':' in the Basic credential")
			}
			id, _ := url.QueryUnescape(encID)
			secret, _ := url.QueryUnescape(encSecret)
			if id != tc.id || secret != tc.secret {
				t.Fatalf("server decoded (%q, %q), want (%q, %q)", id, secret, tc.id, tc.secret)
			}
			if got.form.Has("client_id") || got.form.Has("client_secret") {
				t.Fatalf("client_secret_basic put client fields in the body: %q", got.body)
			}
		})
	}
}

func TestRequestShape(t *testing.T) {
	as := newTestAS(t, okAnswer())
	if _, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t))); err != nil {
		t.Fatalf("RequestToken: %v", err)
	}
	got := as.last.Load()
	if got.method != http.MethodPost {
		t.Errorf("method = %q, want POST", got.method)
	}
	if got.path != "/oauth2/token" {
		t.Errorf("path = %q", got.path)
	}
	if got.rawQuery != "" {
		t.Errorf("query = %q, want none", got.rawQuery)
	}
	if got.contentType != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q", got.contentType)
	}
	if got.accept != "application/json" {
		t.Errorf("Accept = %q", got.accept)
	}
	if got.body != "grant_type=client_credentials" {
		t.Errorf("body = %q, want exactly grant_type=client_credentials", got.body)
	}
}

func TestClientSecretPost(t *testing.T) {
	as := newTestAS(t, okAnswer())
	req := basicRequest(as.endpoint(t))
	req.AuthMethod = AuthClientSecretPost
	req.ClientID = "a:b c+d"
	if _, err := RequestToken(context.Background(), as.srv.Client(), req); err != nil {
		t.Fatalf("RequestToken: %v", err)
	}
	got := as.last.Load()
	if got.auth != "" {
		t.Errorf("client_secret_post sent Authorization %q", got.auth)
	}
	if got.form.Get("client_id") != "a:b c+d" || got.form.Get("client_secret") != canarySecret {
		t.Errorf("body client fields = (%q, %q)", got.form.Get("client_id"), got.form.Get("client_secret"))
	}
	if len(got.form) != 3 || got.form.Get("grant_type") != "client_credentials" {
		t.Errorf("body = %q, want grant_type, client_id and client_secret only", got.body)
	}
}

func TestAuthNone(t *testing.T) {
	as := newTestAS(t, okAnswer())
	req := basicRequest(as.endpoint(t))
	req.AuthMethod = AuthNone
	req.Secret = nil
	if _, err := RequestToken(context.Background(), as.srv.Client(), req); err != nil {
		t.Fatalf("RequestToken: %v", err)
	}
	got := as.last.Load()
	if got.auth != "" {
		t.Errorf("none sent Authorization %q", got.auth)
	}
	if got.form.Has("client_secret") {
		t.Errorf("none sent client_secret: %q", got.body)
	}
	if got.form.Get("client_id") != "svc-ci-7" || len(got.form) != 2 {
		t.Errorf("body = %q, want grant_type and client_id only", got.body)
	}
}

// TestOnlyConfiguredFields: the body carries the caller's form keys and the
// auth-method fields, nothing else (Beads Cloud answers 400 to unknown keys).
func TestOnlyConfiguredFields(t *testing.T) {
	as := newTestAS(t, okAnswer())
	req := basicRequest(as.endpoint(t))
	req.Form = url.Values{
		"grant_type": {"client_credentials"},
		"scope":      {"beads:read beads:write"},
		"audience":   {"beads"},
		"resource":   {"https://api.example.com/beads/api/v0"},
	}
	if _, err := RequestToken(context.Background(), as.srv.Client(), req); err != nil {
		t.Fatalf("RequestToken: %v", err)
	}
	got := as.last.Load()
	want := "audience=beads&grant_type=client_credentials&resource=https%3A%2F%2Fapi.example.com%2Fbeads%2Fapi%2Fv0&scope=beads%3Aread+beads%3Awrite"
	if got.body != want {
		t.Errorf("body = %q, want %q", got.body, want)
	}
}

func TestRequestTokenDoesNotMutateForm(t *testing.T) {
	as := newTestAS(t, okAnswer())
	req := basicRequest(as.endpoint(t))
	req.AuthMethod = AuthClientSecretPost
	if _, err := RequestToken(context.Background(), as.srv.Client(), req); err != nil {
		t.Fatalf("RequestToken: %v", err)
	}
	if len(req.Form) != 1 {
		t.Fatalf("caller's Form was mutated: %v", req.Form)
	}
}

func TestInvalidRequestsSendNothing(t *testing.T) {
	as := newTestAS(t, okAnswer())
	ep := as.endpoint(t)
	mustParse := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatalf("parse %q: %v", s, err)
		}
		return u
	}
	cases := []struct {
		name   string
		mutate func(*TokenRequest)
	}{
		{"nil endpoint", func(r *TokenRequest) { r.Endpoint = nil }},
		{"relative endpoint", func(r *TokenRequest) { r.Endpoint = mustParse("/token") }},
		{"ftp endpoint", func(r *TokenRequest) { r.Endpoint = mustParse("ftp://auth.example.com/token") }},
		{"empty hostname", func(r *TokenRequest) { r.Endpoint = mustParse("http://:" + ep.Port() + "/oauth2/token") }},
		{"header sets Authorization", func(r *TokenRequest) { r.Header = http.Header{"authorization": {"Bearer x"}} }},
		{"header sets Content-Type", func(r *TokenRequest) { r.Header = http.Header{"Content-Type": {"text/plain"}} }},
		{"header sets Accept", func(r *TokenRequest) { r.Header = http.Header{"Accept": {"*/*"}} }},
		{"header sets Host", func(r *TokenRequest) { r.Header = http.Header{"Host": {"evil.example"}} }},
		{"header value with CRLF", func(r *TokenRequest) { r.Header = http.Header{"Dpop": {"a\r\nX-Injected: 1"}} }},
		{"header name with a colon", func(r *TokenRequest) { r.Header = http.Header{"Bad:Name": {"x"}} }},
		{"fragment", func(r *TokenRequest) { r.Endpoint = mustParse(ep.String() + "#frag") }},
		{"userinfo", func(r *TokenRequest) {
			u := *ep
			u.User = url.UserPassword("svc", canarySecret)
			r.Endpoint = &u
		}},
		{"empty auth method", func(r *TokenRequest) { r.AuthMethod = "" }},
		{"private_key_jwt", func(r *TokenRequest) { r.AuthMethod = "private_key_jwt" }},
		{"tls_client_auth", func(r *TokenRequest) { r.AuthMethod = "tls_client_auth" }},
		{"empty client id", func(r *TokenRequest) { r.ClientID = "" }},
		{"control in client id", func(r *TokenRequest) { r.ClientID = "svc\n7" }},
		{"basic without secret", func(r *TokenRequest) { r.Secret = nil }},
		{"post without secret", func(r *TokenRequest) { r.AuthMethod = AuthClientSecretPost; r.Secret = nil }},
		{"none with secret", func(r *TokenRequest) { r.AuthMethod = AuthNone }},
		{"no grant_type", func(r *TokenRequest) { r.Form = url.Values{"scope": {"x"}} }},
		{"empty grant_type", func(r *TokenRequest) { r.Form = url.Values{"grant_type": {""}} }},
		{"nil form", func(r *TokenRequest) { r.Form = nil }},
		{"form carries client_secret", func(r *TokenRequest) { r.Form.Set("client_secret", canarySecret) }},
		{"form carries client_id", func(r *TokenRequest) { r.Form.Set("client_id", "other") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := basicRequest(ep)
			req.Form = url.Values{"grant_type": {"client_credentials"}}
			tc.mutate(&req)
			_, err := RequestToken(context.Background(), as.srv.Client(), req)
			e := asError(t, err)
			if e.Kind != KindRequest {
				t.Errorf("Kind = %q, want %q", e.Kind, KindRequest)
			}
		})
	}
	if n := as.hits.Load(); n != 0 {
		t.Fatalf("an invalid request reached the server %d times", n)
	}
}

func TestNilClientRefused(t *testing.T) {
	_, err := RequestToken(context.Background(), nil, basicRequest(&url.URL{Scheme: "https", Host: "auth.example.com", Path: "/token"}))
	if e := asError(t, err); e.Kind != KindRequest {
		t.Fatalf("Kind = %q, want %q", e.Kind, KindRequest)
	}
}

// TestRedirectRefused: a 3xx is an error naming the endpoint, never followed,
// even when the caller's client would follow it, and the caller's client is
// left unchanged.
func TestRedirectRefused(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			target := newTestAS(t, okAnswer())
			as := newTestAS(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.srv.URL+"/stolen", status)
			})
			hc := as.srv.Client()
			hc.CheckRedirect = func(*http.Request, []*http.Request) error { return nil }
			before := fmt.Sprintf("%p", hc.CheckRedirect)

			_, err := RequestToken(context.Background(), hc, basicRequest(as.endpoint(t)))
			e := asError(t, err)
			if e.Kind != KindRedirect || e.HTTPStatus != status {
				t.Fatalf("Kind/HTTPStatus = %q/%d, want %q/%d", e.Kind, e.HTTPStatus, KindRedirect, status)
			}
			if !strings.Contains(e.Error(), as.endpoint(t).String()) {
				t.Errorf("error does not name the endpoint: %v", e)
			}
			if strings.Contains(e.Error(), "/stolen") {
				t.Errorf("error echoes the Location: %v", e)
			}
			if n := target.hits.Load(); n != 0 {
				t.Fatalf("the redirect was followed (%d hits)", n)
			}
			if after := fmt.Sprintf("%p", hc.CheckRedirect); after != before {
				t.Fatalf("the caller's CheckRedirect was replaced")
			}
		})
	}
}

func TestSuccess(t *testing.T) {
	body := `{
		"access_token": "` + canaryToken + `",
		"token_type": "bEaReR",
		"expires_in": 90,
		"scope": "beads:read",
		"refresh_token": "` + canaryRefresh + `",
		"id_token": "` + canaryIDToken + `",
		"issued_token_type": "urn:ietf:params:oauth:token-type:access_token",
		"unknown_field": {"nested": [1, 2, 3]},
		"another": null
	}`
	as := newTestAS(t, jsonAnswer(http.StatusOK, body))
	before := time.Now()
	got, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
	if err != nil {
		t.Fatalf("RequestToken: %v", err)
	}
	if got.ReceivedAt.Before(before) || got.ReceivedAt.After(time.Now()) {
		t.Errorf("ReceivedAt = %v, want within the call", got.ReceivedAt)
	}
	want := TokenResponse{
		ReceivedAt:      got.ReceivedAt,
		IDToken:         canaryIDToken,
		AccessToken:     canaryToken,
		TokenType:       "bEaReR",
		Scope:           "beads:read",
		RefreshToken:    canaryRefresh,
		IssuedTokenType: "urn:ietf:params:oauth:token-type:access_token",
		ExpiresIn:       90,
	}
	if got != want {
		// Not %v: the renderings redact the tokens being compared.
		t.Fatalf("response mismatch: access %v refresh %v id %v type %q scope %q issued %q expires %d",
			got.AccessToken == want.AccessToken, got.RefreshToken == want.RefreshToken, got.IDToken == want.IDToken,
			got.TokenType, got.Scope, got.IssuedTokenType, got.ExpiresIn)
	}
}

// TestTokenTypeVerbatim: policy on token_type lives in the callers.
func TestTokenTypeVerbatim(t *testing.T) {
	for _, tt := range []string{"Bearer", "bearer", "DPoP", "N_A", "mac"} {
		as := newTestAS(t, jsonAnswer(http.StatusOK, `{"access_token":"x","token_type":"`+tt+`"}`))
		got, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		if err != nil {
			t.Fatalf("%s: %v", tt, err)
		}
		if got.TokenType != tt {
			t.Errorf("TokenType = %q, want %q", got.TokenType, tt)
		}
	}
}

func TestSuccessStatusOther2xx(t *testing.T) {
	as := newTestAS(t, jsonAnswer(http.StatusCreated, `{"access_token":"x","token_type":"Bearer"}`))
	if _, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t))); err != nil {
		t.Fatalf("RequestToken: %v", err)
	}
}

func TestExpiresIn(t *testing.T) {
	valid := []struct {
		raw  string
		want int64
	}{
		{``, 0}, // absent
		{`,"expires_in":null`, 0},
		{`,"expires_in":1`, 1},
		{`,"expires_in":3600`, 3600},
		{`,"expires_in":"3600"`, 3600}, // digit string tolerated
		{`,"expires_in":31536000`, 31536000},
		{`,"expires_in":"31536000"`, 31536000},
	}
	for _, tc := range valid {
		as := newTestAS(t, jsonAnswer(http.StatusOK, `{"access_token":"x","token_type":"Bearer"`+tc.raw+`}`))
		got, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		if err != nil {
			t.Errorf("expires_in %q: %v", tc.raw, err)
			continue
		}
		if got.ExpiresIn != tc.want {
			t.Errorf("expires_in %q: ExpiresIn = %d, want %d", tc.raw, got.ExpiresIn, tc.want)
		}
	}
	invalid := []string{
		`0`, `-1`, `1.5`, `1e3`, `"abc"`, `""`, `"-5"`, `"+5"`, `" 5"`, `"0"`, `true`,
		`{}`, `[]`, `9223372036854775808`, `"99999999999999999999"`,
		`31536001`, `"31536001"`, `9223372036854775807`, `9223372037`, `18446744074`,
	}
	for _, raw := range invalid {
		as := newTestAS(t, jsonAnswer(http.StatusOK, `{"access_token":"`+canaryToken+`","token_type":"Bearer","expires_in":`+raw+`}`))
		_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		e := asError(t, err)
		if e.Kind != KindMalformed {
			t.Errorf("expires_in %s: Kind = %q, want %q", raw, e.Kind, KindMalformed)
		}
		if !strings.Contains(e.Error(), "expires_in") {
			t.Errorf("expires_in %s: error does not name the field: %v", raw, e)
		}
	}
}

func TestMalformedSuccess(t *testing.T) {
	cases := map[string]string{
		"not json":              `access_token=` + canaryToken + `&token_type=Bearer`,
		"html":                  `<html>` + canaryToken + `</html>`,
		"array":                 `[{"access_token":"` + canaryToken + `","token_type":"Bearer"}]`,
		"trailing data":         `{"access_token":"` + canaryToken + `","token_type":"Bearer"} {}`,
		"empty body":            ``,
		"missing access_token":  `{"token_type":"Bearer","note":"` + canaryToken + `"}`,
		"empty access_token":    `{"access_token":"","token_type":"Bearer"}`,
		"numeric access_token":  `{"access_token":12345,"token_type":"Bearer"}`,
		"missing token_type":    `{"access_token":"` + canaryToken + `"}`,
		"empty token_type":      `{"access_token":"` + canaryToken + `","token_type":""}`,
		"null token_type":       `{"access_token":"` + canaryToken + `","token_type":null}`,
		"numeric scope":         `{"access_token":"` + canaryToken + `","token_type":"Bearer","scope":7}`,
		"object refresh_token":  `{"access_token":"` + canaryToken + `","token_type":"Bearer","refresh_token":{}}`,
		"truncated":             `{"access_token":"` + canaryToken,
		"error body with a 200": `{"error":"invalid_client"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			as := newTestAS(t, jsonAnswer(http.StatusOK, body))
			_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
			e := asError(t, err)
			if e.Kind != KindMalformed || e.HTTPStatus != http.StatusOK {
				t.Fatalf("Kind/HTTPStatus = %q/%d, want %q/200", e.Kind, e.HTTPStatus, KindMalformed)
			}
			if !strings.Contains(e.Error(), as.endpoint(t).String()) {
				t.Errorf("error does not name the endpoint: %v", e)
			}
		})
	}
}

func TestResponseCap(t *testing.T) {
	pad := func(n int) string {
		// A valid token response padded with trailing whitespace to n bytes.
		base := `{"access_token":"` + canaryToken + `","token_type":"Bearer"}`
		return base + strings.Repeat(" ", n-len(base))
	}
	t.Run("exactly 64 KiB is read", func(t *testing.T) {
		as := newTestAS(t, jsonAnswer(http.StatusOK, pad(MaxResponseBytes)))
		if _, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t))); err != nil {
			t.Fatalf("RequestToken: %v", err)
		}
	})
	t.Run("one byte over is refused", func(t *testing.T) {
		as := newTestAS(t, jsonAnswer(http.StatusOK, pad(MaxResponseBytes+1)))
		_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		e := asError(t, err)
		if e.Kind != KindOversize || e.HTTPStatus != http.StatusOK {
			t.Fatalf("Kind/HTTPStatus = %q/%d, want %q/200", e.Kind, e.HTTPStatus, KindOversize)
		}
	})
	t.Run("an endless body stops at the cap", func(t *testing.T) {
		// The server writes until the client hangs up. Only the cap ends the
		// read before the deadline; without it this is a transport error.
		as := newTestAS(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			chunk := bytes.Repeat([]byte("a"), 32<<10)
			for r.Context().Err() == nil {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		start := time.Now()
		_, err := RequestToken(ctx, as.srv.Client(), basicRequest(as.endpoint(t)))
		if e := asError(t, err); e.Kind != KindOversize {
			t.Fatalf("Kind = %q, want %q (after %v)", e.Kind, KindOversize, time.Since(start))
		}
	})
	t.Run("an oversized error body is refused", func(t *testing.T) {
		big := `{"error":"invalid_client","error_description":"` + strings.Repeat("x", MaxResponseBytes) + `"}`
		as := newTestAS(t, jsonAnswer(http.StatusBadRequest, big))
		_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		e := asError(t, err)
		if e.Kind != KindOversize || e.HTTPStatus != http.StatusBadRequest || e.Code != "" {
			t.Fatalf("Kind/HTTPStatus/Code = %q/%d/%q, want %q/400/\"\"", e.Kind, e.HTTPStatus, e.Code, KindOversize)
		}
	})
}

func TestErrorResponse(t *testing.T) {
	desc := "client\tauthentication\x00 failed\r\nfor ‮evil‬ " + strings.Repeat("€", 400)
	descJSON, err := json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"error":"invalid_client","error_description":` + string(descJSON) + `,"error_uri":"https://auth.example.com/e"}`
	as := newTestAS(t, jsonAnswer(http.StatusUnauthorized, body))
	_, err = RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
	e := asError(t, err)
	if e.Kind != KindOAuth || e.Code != "invalid_client" || e.HTTPStatus != http.StatusUnauthorized {
		t.Fatalf("Kind/Code/HTTPStatus = %q/%q/%d", e.Kind, e.Code, e.HTTPStatus)
	}
	if n := utf8.RuneCountInString(e.Description); n != MaxDescriptionRunes {
		t.Errorf("Description has %d runes, want exactly %d (cut at the cap)", n, MaxDescriptionRunes)
	}
	if !utf8.ValidString(e.Description) {
		t.Errorf("the cut Description is not valid UTF-8: %q", e.Description)
	}
	if e.Withheld {
		t.Errorf("a description without a credential was withheld")
	}
	for _, r := range e.Description {
		if r < 0x20 || r == 0x7f || r == '‮' || r == '‬' {
			t.Errorf("Description keeps control/format rune %U: %q", r, e.Description)
		}
	}
	if !strings.HasPrefix(e.Description, "client authentication failed for evil €€") {
		t.Errorf("Description = %q", e.Description)
	}
	if strings.Contains(e.Description, "\n") || strings.Contains(e.Error(), "\n") {
		t.Errorf("error is not one line: %q", e.Error())
	}
	for _, want := range []string{as.endpoint(t).String(), "invalid_client", "401"} {
		if !strings.Contains(e.Error(), want) {
			t.Errorf("error %q lacks %q", e.Error(), want)
		}
	}
}

func TestErrorCodes(t *testing.T) {
	for _, code := range []string{"invalid_request", "invalid_client", "invalid_grant", "unauthorized_client", "unsupported_grant_type", "invalid_scope"} {
		as := newTestAS(t, jsonAnswer(http.StatusBadRequest, `{"error":"`+code+`"}`))
		_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		e := asError(t, err)
		if e.Kind != KindOAuth || e.Code != code || e.Description != "" {
			t.Errorf("%s: Kind/Code/Description = %q/%q/%q", code, e.Kind, e.Code, e.Description)
		}
	}
}

func TestErrorCodeSanitized(t *testing.T) {
	as := newTestAS(t, jsonAnswer(http.StatusBadRequest, `{"error":"bad\n\"code\\`+strings.Repeat("z", 200)+`"}`))
	_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
	e := asError(t, err)
	if e.Kind != KindOAuth {
		t.Fatalf("Kind = %q", e.Kind)
	}
	if e.Code != "badcode"+strings.Repeat("z", MaxCodeBytes-len("badcode")) {
		t.Errorf("Code not sanitized: %q", e.Code)
	}
}

func TestNonOAuthErrorStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"html 500", http.StatusInternalServerError, "<html>" + canaryToken + "</html>"},
		{"json without error", http.StatusBadGateway, `{"message":"` + canaryToken + `"}`},
		{"empty error", http.StatusBadRequest, `{"error":""}`},
		{"numeric error", http.StatusBadRequest, `{"error":400}`},
		{"empty body 404", http.StatusNotFound, ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := newTestAS(t, jsonAnswer(tc.status, tc.body))
			_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
			e := asError(t, err)
			if e.Kind != KindHTTP || e.HTTPStatus != tc.status || e.Code != "" {
				t.Fatalf("Kind/HTTPStatus/Code = %q/%d/%q", e.Kind, e.HTTPStatus, e.Code)
			}
			if !strings.Contains(e.Error(), as.endpoint(t).String()) || !strings.Contains(e.Error(), fmt.Sprint(tc.status)) {
				t.Errorf("error should name the endpoint and status: %v", e)
			}
		})
	}
}

func TestRetryAfter(t *testing.T) {
	future := time.Now().Add(120 * time.Second).UTC().Format(http.TimeFormat)
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	cases := []struct {
		name     string
		status   int
		header   string
		present  bool
		min, max time.Duration
	}{
		{"seconds 429", http.StatusTooManyRequests, "7", true, 7 * time.Second, 7 * time.Second},
		{"seconds 503", http.StatusServiceUnavailable, "3", true, 3 * time.Second, 3 * time.Second},
		{"zero", http.StatusTooManyRequests, "0", true, 0, 0},
		{"http-date", http.StatusServiceUnavailable, future, true, 115 * time.Second, 121 * time.Second},
		{"rfc850 date", http.StatusServiceUnavailable, time.Now().Add(60 * time.Second).UTC().Format("Monday, 02-Jan-06 15:04:05 GMT"), true, 55 * time.Second, 61 * time.Second},
		{"past date is a present 0", http.StatusServiceUnavailable, past, true, 0, 0},
		{"saturates past time.Duration", http.StatusTooManyRequests, "9300000000", true, MaxRetryAfter, MaxRetryAfter},
		{"saturates past int64", http.StatusTooManyRequests, "99999999999999999999", true, MaxRetryAfter, MaxRetryAfter},
		{"largest exact", http.StatusTooManyRequests, "9223372036", true, 9223372036 * time.Second, 9223372036 * time.Second},
		{"negative", http.StatusTooManyRequests, "-5", false, 0, 0},
		{"fraction", http.StatusTooManyRequests, "1.5", false, 0, 0},
		{"garbage", http.StatusTooManyRequests, "soon", false, 0, 0},
		{"absent", http.StatusTooManyRequests, "", false, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := newTestAS(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":"slow_down"}`)
			})
			_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
			e := asError(t, err)
			if e.HTTPStatus != tc.status {
				t.Fatalf("HTTPStatus = %d", e.HTTPStatus)
			}
			if e.RetryAfterPresent != tc.present {
				t.Fatalf("RetryAfterPresent = %v, want %v", e.RetryAfterPresent, tc.present)
			}
			if e.RetryAfter < tc.min || e.RetryAfter > tc.max {
				t.Fatalf("RetryAfter = %v, want in [%v, %v]", e.RetryAfter, tc.min, tc.max)
			}
			if got := strings.Contains(e.Error(), "retry after"); got != tc.present {
				t.Errorf("error mentions a retry delay = %v, want %v: %v", got, tc.present, e)
			}
		})
	}
	t.Run("on a non-JSON error", func(t *testing.T) {
		as := newTestAS(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "4")
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		e := asError(t, err)
		if e.Kind != KindHTTP || e.RetryAfter != 4*time.Second || !e.RetryAfterPresent {
			t.Fatalf("Kind/RetryAfter/present = %q/%v/%v", e.Kind, e.RetryAfter, e.RetryAfterPresent)
		}
		if !strings.Contains(e.Error(), "retry after 4s") {
			t.Errorf("error does not mention the retry delay: %v", e)
		}
	})
}

// TestParseRetryAfterDirect covers what net/http normalizes away before a
// header reaches RequestToken (surrounding whitespace).
func TestParseRetryAfterDirect(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		in      string
		want    time.Duration
		present bool
	}{
		{" 3 ", 3 * time.Second, true},
		{"\t12\t", 12 * time.Second, true},
		{" ", 0, false},
		{"Thu, 17 Dec 2026 12:00:30 GMT", 30 * time.Second, true},
		{" Thu, 17 Dec 2026 12:00:30 GMT ", 30 * time.Second, true},
		{"Thu, 17 Dec 2026 11:00:00 GMT", 0, true},
		{"9223372037", MaxRetryAfter, true},
	}
	for _, tc := range cases {
		got, present := parseRetryAfter(tc.in, now)
		if got != tc.want || present != tc.present {
			t.Errorf("parseRetryAfter(%q) = (%v, %v), want (%v, %v)", tc.in, got, present, tc.want, tc.present)
		}
	}
}

func TestContextDeadline(t *testing.T) {
	release := make(chan struct{})
	as := newTestAS(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := RequestToken(ctx, as.srv.Client(), basicRequest(as.endpoint(t)))
	e := asError(t, err)
	if e.Kind != KindTransport {
		t.Fatalf("Kind = %q, want %q", e.Kind, KindTransport)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("errors.Is(err, context.DeadlineExceeded) = false: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("RequestToken took %v; the deadline was not honored", elapsed)
	}
}

func TestContextDeadlineWhileReadingBody(t *testing.T) {
	release := make(chan struct{})
	as := newTestAS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"access_token":`)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := RequestToken(ctx, as.srv.Client(), basicRequest(as.endpoint(t)))
	e := asError(t, err)
	if e.Kind != KindTransport || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Kind = %q, err = %v; want a transport error wrapping the deadline", e.Kind, err)
	}
}

func TestConnectionRefused(t *testing.T) {
	as := newTestAS(t, okAnswer())
	ep := as.endpoint(t)
	hc := as.srv.Client()
	as.srv.Close()
	_, err := RequestToken(context.Background(), hc, basicRequest(ep))
	if e := asError(t, err); e.Kind != KindTransport {
		t.Fatalf("Kind = %q, want %q", e.Kind, KindTransport)
	}
}

// TestRenderingsAreRedacted: String, GoString and slog never carry the secret
// or a token.
func TestRenderingsAreRedacted(t *testing.T) {
	req := basicRequest(&url.URL{Scheme: "https", Host: "auth.example.com", Path: "/token"})
	req.Header = http.Header{"Dpop": {canaryToken}}
	req.Form.Set("refresh_token", canaryRefresh)
	resp := TokenResponse{AccessToken: canaryToken, RefreshToken: canaryRefresh, IDToken: canaryIDToken, TokenType: "Bearer", ExpiresIn: 60}
	type exported struct {
		Req  TokenRequest
		Resp TokenResponse
		Err  Error
	}
	errV := Error{Kind: KindOAuth, Endpoint: "https://auth.example.com/token", HTTPStatus: 401, Code: "invalid_client"}
	verbs := []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%o", "%b", "%c", "%U", "%t", "%e", "%10.3v", "%-40s"}
	for _, v := range []any{req, &req, resp, &resp, errV, &errV, exported{req, resp, errV}, &exported{req, resp, errV}, []TokenRequest{req}, map[string]TokenResponse{"k": resp}} {
		for _, verb := range verbs {
			assertNoCanary(t, fmt.Sprintf("%s of %T", verb, v), fmt.Sprintf(verb, v))
		}
	}
	if s := fmt.Sprintf("%v", errV); s != errV.Error() {
		t.Errorf("%%v of Error = %q, want Error()", s)
	}
	if s := fmt.Sprintf("%#v", req); !strings.Contains(s, "svc-ci-7") || strings.Contains(s, "[") && strings.Contains(s, " 67 ") {
		t.Errorf("%%#v of TokenRequest = %q", s)
	}
	if s := req.String(); !strings.Contains(s, "svc-ci-7") || !strings.Contains(s, "auth.example.com") {
		t.Errorf("TokenRequest.String() should name the client and endpoint: %s", s)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	log.Info("x", "req", req, "resp", resp, "preq", &req, "presp", &resp)
	log.Info("y", slog.Any("req", req), slog.Any("resp", resp))
	slog.New(slog.NewTextHandler(&buf, nil)).Info("z", "req", req, "resp", resp, "e", exported{req, resp, errV})
	assertNoCanary(t, "slog", buf.String())
}

// TestNoCanaryInAnyError drives every failure path once more and checks every
// rendering for the secret, the Basic credential and the token.
func TestNoCanaryInAnyError(t *testing.T) {
	answers := map[string]http.HandlerFunc{
		"oauth error echoing the secret": jsonAnswer(http.StatusUnauthorized, `{"error":"invalid_client","error_description":"bad secret `+canarySecret+`"}`),
		"oauth error echoing the basic":  jsonAnswer(http.StatusUnauthorized, `{"error":"invalid_client","error_description":"got `+base64.StdEncoding.EncodeToString([]byte("svc-ci-7:"+canarySecret))+`"}`),
		"oauth error echoing encoded":    jsonAnswer(http.StatusUnauthorized, `{"error":"invalid_client","error_description":"got `+url.QueryEscape(canarySecret)+`"}`),
		"secret split by controls":       jsonAnswer(http.StatusUnauthorized, `{"error":"invalid_client","error_description":"CANARY+SEC\u0000%RET 7f3a9c-é?ÿé"}`),
		"secret in the code":             jsonAnswer(http.StatusUnauthorized, `{"error":"`+canarySecret+`"}`),
		"html echoing the token":         jsonAnswer(http.StatusInternalServerError, canaryToken),
		"malformed echoing the token":    jsonAnswer(http.StatusOK, `{"access_token":"`+canaryToken+`"}`),
		"redirect":                       func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/?"+canarySecret, http.StatusFound) },
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			as := newTestAS(t, answer)
			for _, method := range []string{AuthClientSecretBasic, AuthClientSecretPost} {
				req := basicRequest(as.endpoint(t))
				req.AuthMethod = method
				_, err := RequestToken(context.Background(), as.srv.Client(), req)
				asError(t, err)
			}
		})
	}
}
