package oauth

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func oauthErrBody(t *testing.T, code, desc string) string {
	t.Helper()
	m := map[string]string{"error": code}
	if desc != "" {
		m["error_description"] = desc
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rawServer answers every request with raw bytes on the wire: a response
// that is not valid HTTP.
func rawServer(t *testing.T, raw string) *url.URL {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString(raw)
		_ = buf.Flush()
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL + "/oauth2/token")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func lowerHex(s string) string {
	enc := url.QueryEscape(s)
	var b strings.Builder
	for i := 0; i < len(enc); i++ {
		if enc[i] == '%' && i+2 < len(enc) {
			b.WriteByte('%')
			b.WriteString(strings.ToLower(enc[i+1 : i+3]))
			i += 2
			continue
		}
		b.WriteByte(enc[i])
	}
	return b.String()
}

// TestEchoedCredentialWithheld: an error or error_description that echoes
// the secret in any form is withheld whole, never spliced.
func TestEchoedCredentialWithheld(t *testing.T) {
	// "svc-ci-07a:" is 11 bytes, so base64(id:secret) does not contain
	// base64(secret) by alignment: each needle is tested on its own.
	const id = "svc-ci-07a"
	secret := canarySecret // '+', '%', a space and non-ASCII
	q := url.QueryEscape(secret)
	pct20 := strings.ReplaceAll(q, "+", "%20")
	cases := []struct {
		name, secret, code, desc string
		needles                  []string
	}{
		{"raw", secret, "invalid_client", "bad secret " + secret + " here", []string{secret}},
		{"raw, plain secret", "CANARY-SECRET-7f3a9c", "invalid_client", "bad secret CANARY-SECRET-7f3a9c here", []string{"CANARY-SECRET-7f3a9c"}},
		{"form-encoded, upper hex", secret, "invalid_client", "got " + q, []string{q}},
		{"form-encoded, lower hex", secret, "invalid_client", "got " + lowerHex(secret), []string{lowerHex(secret)}},
		{"percent-encoded, %20 for space", secret, "invalid_client", "got " + pct20, []string{pct20}},
		{"percent-encoded, lower hex and %20", secret, "invalid_client", "got " + strings.ReplaceAll(lowerHex(secret), "+", "%20"), []string{strings.ReplaceAll(lowerHex(secret), "+", "%20")}},
		{"base64(secret)", secret, "invalid_client", "got " + base64.StdEncoding.EncodeToString([]byte(secret)), []string{base64.StdEncoding.EncodeToString([]byte(secret))}},
		{"base64url(secret), no padding", secret, "invalid_client", "got " + base64.RawURLEncoding.EncodeToString([]byte(secret)), []string{base64.RawURLEncoding.EncodeToString([]byte(secret))}},
		{"Basic credential", secret, "invalid_client", "got Basic " + basicCredential(id, []byte(secret)), []string{basicCredential(id, []byte(secret))}},
		{"Basic credential without padding", "CANARY-SECRET-7f3a9c", "invalid_client", "got " + base64.RawStdEncoding.EncodeToString([]byte(id+":CANARY-SECRET-7f3a9c")), []string{base64.RawStdEncoding.EncodeToString([]byte(id + ":CANARY-SECRET-7f3a9c"))}},
		{"base64(raw id:secret)", secret, "invalid_client", "got " + base64.StdEncoding.EncodeToString([]byte(id+":"+secret)), []string{base64.StdEncoding.EncodeToString([]byte(id + ":" + secret))}},
		{"split by a NUL", secret, "invalid_client", "CANARY+SEC\x00%RET 7f3a9c-é?ÿé", []string{"CANARY+SEC %RET", "CANARY+SEC%RET"}},
		{"percent-encoded '%' only, literal '+' (the non-plus view)", secret, "invalid_client", "got " + strings.Replace(secret, "%", "%25", 1), []string{strings.Replace(secret, "%", "%25", 1)}},
		{"base64(secret), no padding", secret, "invalid_client", "got " + base64.RawStdEncoding.EncodeToString([]byte(secret)), []string{base64.RawStdEncoding.EncodeToString([]byte(secret))}},
		{"base64url(secret), padded", secret, "invalid_client", "got " + base64.URLEncoding.EncodeToString([]byte(secret)), []string{base64.URLEncoding.EncodeToString([]byte(secret))}},
		{"base64(secret), line-wrapped", secret, "invalid_client", "got " + base64.StdEncoding.EncodeToString([]byte(secret))[:16] + "\r\n" + base64.StdEncoding.EncodeToString([]byte(secret))[16:], []string{base64.StdEncoding.EncodeToString([]byte(secret))[16:]}},
		{"Basic credential, split by a space", secret, "invalid_client", "got " + basicCredential(id, []byte(secret))[:10] + " " + basicCredential(id, []byte(secret))[10:], []string{basicCredential(id, []byte(secret))[10:]}},
		{"base64url(raw id:secret)", secret, "invalid_client", "got " + base64.URLEncoding.EncodeToString([]byte(id+":"+secret)), []string{base64.URLEncoding.EncodeToString([]byte(id + ":" + secret))}},
		{"base64url(raw id:secret), no padding", secret, "invalid_client", "got " + base64.RawURLEncoding.EncodeToString([]byte(id+":"+secret)), []string{base64.RawURLEncoding.EncodeToString([]byte(id + ":" + secret))}},
		{"as the code, revealed by the filter", "CANARY-SECRET-7f3a9c", `CANARY"-SECRET-7f3a9c`, "", []string{"CANARY-SECRET-7f3a9c"}},
		{"plain secret split by a NUL", "CANARY-SECRET-7f3a9c", "invalid_client", "CANARY-SECRET\x00-7f3a9c", []string{"CANARY-SECRET -7f3a9c", "CANARY-SECRET"}},
		{"secret with a tab", "CANARY\tSECRET-tab", "invalid_client", "bad CANARY\tSECRET-tab", []string{"CANARY SECRET-tab", "CANARYSECRET-tab"}},
		{"secret with two spaces", "CANARY  SECRET-2sp", "invalid_client", "bad CANARY  SECRET-2sp", []string{"CANARY SECRET-2sp"}},
		{"secret with U+200B", "CANARY​SECRET-zw", "invalid_client", "bad CANARY​SECRET-zw", []string{"CANARY SECRET-zw", "CANARYSECRET-zw"}},
		{"as the code, non-ASCII", "pässwörd-CANARY-123", "pässwörd-CANARY-123", "", []string{"psswrd-CANARY-123", "CANARY-123"}},
		{"as the code, with a quote", `CANARY"SECRET-q`, `CANARY"SECRET-q`, "", []string{"CANARYSECRET-q"}},
		{"as the code, encoded", secret, q, "", []string{q, "CANARY"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := newTestAS(t, jsonAnswer(http.StatusUnauthorized, oauthErrBody(t, tc.code, tc.desc)))
			for _, method := range []string{AuthClientSecretBasic, AuthClientSecretPost} {
				req := basicRequest(as.endpoint(t))
				req.ClientID = id
				req.AuthMethod = method
				req.Secret = []byte(tc.secret)
				_, err := RequestToken(context.Background(), as.srv.Client(), req)
				e := asError(t, err)
				if e.Kind != KindOAuth || !e.Withheld || e.Description != "" {
					t.Fatalf("Kind/Withheld/Description = %q/%v/%q, want oauth/true/\"\"", e.Kind, e.Withheld, e.Description)
				}
				if strings.Contains(e.Error(), "[redacted]") {
					t.Errorf("a placeholder was spliced in: %v", e)
				}
				for _, n := range append(tc.needles, tc.secret) {
					if strings.Contains(e.Error(), n) || strings.Contains(e.Code, n) {
						t.Errorf("%q leaks in %q (Code %q)", n, e.Error(), e.Code)
					}
				}
			}
		})
	}
	t.Run("a secret straddling the description cap", func(t *testing.T) {
		// Cut at MaxDescriptionRunes, only a prefix of the secret would be
		// left, which no longer matches: the raw text must be checked first.
		desc := strings.Repeat("x", MaxDescriptionRunes-8) + " " + secret
		as := newTestAS(t, jsonAnswer(http.StatusUnauthorized, oauthErrBody(t, "invalid_client", desc)))
		_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		if e := asError(t, err); !e.Withheld || strings.Contains(e.Error(), "CANARY") {
			t.Fatalf("Withheld = %v: %v", e.Withheld, e)
		}
	})
	t.Run("a secret straddling the code cap", func(t *testing.T) {
		code := strings.Repeat("z", MaxCodeBytes-6) + "CANARY-SECRET-7f3a9c"
		as := newTestAS(t, jsonAnswer(http.StatusUnauthorized, oauthErrBody(t, code, "")))
		req := basicRequest(as.endpoint(t))
		req.Secret = []byte("CANARY-SECRET-7f3a9c")
		_, err := RequestToken(context.Background(), as.srv.Client(), req)
		if e := asError(t, err); !e.Withheld || strings.Contains(e.Error(), "CANARY") {
			t.Fatalf("Withheld = %v: %v", e.Withheld, e)
		}
	})
	t.Run("a code alone is kept when only the description echoes", func(t *testing.T) {
		as := newTestAS(t, jsonAnswer(http.StatusUnauthorized, oauthErrBody(t, "invalid_client", "got "+q)))
		_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		if e := asError(t, err); e.Code != "invalid_client" || !e.Withheld {
			t.Fatalf("Code/Withheld = %q/%v", e.Code, e.Withheld)
		}
	})
	t.Run("a description without the secret is shown", func(t *testing.T) {
		as := newTestAS(t, jsonAnswer(http.StatusUnauthorized, oauthErrBody(t, "invalid_client", "unknown client CANARY")))
		_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		if e := asError(t, err); e.Description != "unknown client CANARY" || e.Withheld {
			t.Fatalf("Description/Withheld = %q/%v", e.Description, e.Withheld)
		}
	})
}

// TestEchoedFormCredentialWithheld: token-bearing form values (a refresh or
// subject token) are credentials too.
func TestEchoedFormCredentialWithheld(t *testing.T) {
	// Listed here, not read from credentialFormKeys, so dropping a key fails.
	for _, key := range []string{"refresh_token", "subject_token", "actor_token", "assertion", "client_assertion", "code", "code_verifier", "device_code", "password"} {
		as := newTestAS(t, jsonAnswer(http.StatusBadRequest, oauthErrBody(t, "invalid_grant", "token "+canaryRefresh+" is revoked")))
		req := basicRequest(as.endpoint(t))
		req.Form = url.Values{"grant_type": {"x"}, key: {canaryRefresh}}
		_, err := RequestToken(context.Background(), as.srv.Client(), req)
		if e := asError(t, err); !e.Withheld || e.Code != "invalid_grant" {
			t.Errorf("%s: Withheld/Code = %v/%q", key, e.Withheld, e.Code)
		}
	}
}

// TestTransportErrorsWithheld: net/http quotes a malformed status or header
// line in its error; a server can put a token there that this package never
// saw, so the text is withheld while errors.Is keeps working.
func TestTransportErrorsWithheld(t *testing.T) {
	cases := map[string]string{
		"status line with the secret": "HTTP/1.1 " + canarySecret + "\r\n\r\n",
		"header line with the secret": "HTTP/1.1 200 OK\r\n" + canarySecret + "\r\n\r\n",
		"status line with a token":    "HTTP/1.1 " + canaryToken + "\r\n\r\n",
		"header line with a token":    "HTTP/1.1 200 OK\r\nX: y\r\n" + canaryToken + "\r\n\r\n",
		"status code with a token":    "HTTP/1.1 2" + canaryToken + " OK\r\n\r\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			ep := rawServer(t, raw)
			_, err := RequestToken(context.Background(), &http.Client{}, basicRequest(ep))
			e := asError(t, err)
			if e.Kind != KindTransport {
				t.Fatalf("Kind = %q, want transport", e.Kind)
			}
			if !strings.Contains(e.Error(), ep.Host) {
				t.Errorf("error does not name the endpoint: %v", e)
			}
		})
	}
	t.Run("a Proxy func error is withheld, neutrally", func(t *testing.T) {
		as := newTestAS(t, okAnswer())
		hc := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
			return nil, errors.New("proxy refused " + canaryToken)
		}}}
		_, err := RequestToken(context.Background(), hc, basicRequest(as.endpoint(t)))
		e := asError(t, err)
		if e.Kind != KindTransport || !strings.HasSuffix(e.Error(), "failed: the request failed (details withheld)") {
			t.Fatalf("Kind = %q: %v", e.Kind, e)
		}
	})
	t.Run("an HTTPS request to an HTTP server is described", func(t *testing.T) {
		as := newTestAS(t, okAnswer())
		ep := as.endpoint(t)
		ep.Scheme = "https"
		_, err := RequestToken(context.Background(), &http.Client{}, basicRequest(ep))
		e := asError(t, err)
		if e.Kind != KindTransport || !errors.Is(err, http.ErrSchemeMismatch) || !strings.Contains(e.Error(), "HTTP response to HTTPS client") {
			t.Fatalf("Kind = %q: %v", e.Kind, e)
		}
	})
	t.Run("errors.Is still sees a deadline", func(t *testing.T) {
		w := &withheldCause{msg: "x", err: fmt.Errorf("wrapped: %w", context.DeadlineExceeded)}
		e := &Error{Kind: KindTransport, cause: w}
		if !errors.Is(e, context.DeadlineExceeded) {
			t.Fatal("errors.Is lost the deadline through withheldCause")
		}
	})
	t.Run("a describable error that echoes the secret is withheld", func(t *testing.T) {
		red := newRedactor("svc", []byte(canarySecret), nil)
		cause := transportCause(&url.Error{Op: "Post", URL: "u", Err: fmt.Errorf("%w: %s", context.Canceled, canarySecret)}, red)
		if strings.Contains(cause.Error(), "CANARY") || !errors.Is(cause, context.Canceled) {
			t.Fatalf("cause = %q, errors.Is(Canceled) = %v", cause, errors.Is(cause, context.Canceled))
		}
	})
}

// TestEndpointQueryRetained: RFC 6749 §3.2 lets a token endpoint carry a
// query, which MUST be retained; it never appears in an error or String().
func TestEndpointQueryRetained(t *testing.T) {
	const query = "p=b2c_1_signin&tenant=QUERYCANARY"
	as := newTestAS(t, jsonAnswer(http.StatusBadRequest, `{"error":"invalid_request"}`))
	ep, err := url.Parse(as.srv.URL + "/tenant/oauth2/v2.0/token?" + query)
	if err != nil {
		t.Fatal(err)
	}
	req := basicRequest(ep)
	_, err = RequestToken(context.Background(), as.srv.Client(), req)
	e := asError(t, err)
	if got := as.last.Load(); got.rawQuery != query || got.path != "/tenant/oauth2/v2.0/token" {
		t.Fatalf("server saw path %q query %q, want the query verbatim", got.path, got.rawQuery)
	}
	if got := as.last.Load(); got.form.Has("p") || got.form.Has("tenant") {
		t.Fatalf("the query leaked into the body: %q", got.body)
	}
	for what, s := range map[string]string{"Error()": e.Error(), "Endpoint": e.Endpoint, "String()": req.String(), "%#v": fmt.Sprintf("%#v", req)} {
		if strings.Contains(s, "QUERYCANARY") {
			t.Errorf("%s carries the query: %s", what, s)
		}
	}

	t.Run("not in a transport error", func(t *testing.T) {
		dead := httptest.NewServer(okAnswer())
		u, _ := url.Parse(dead.URL + "/token?" + query)
		hc := dead.Client()
		dead.Close()
		_, err := RequestToken(context.Background(), hc, basicRequest(u))
		e := asError(t, err)
		if e.Kind != KindTransport {
			t.Fatalf("Kind = %q", e.Kind)
		}
		if strings.Contains(e.Error(), "QUERYCANARY") || strings.Contains(e.Error(), `Post "`) {
			t.Errorf("transport error repeats the URL: %v", e)
		}
		if !strings.Contains(e.Error(), "token request to "+u.Scheme+"://"+u.Host+"/token failed") {
			t.Errorf("transport error does not name the endpoint: %v", e)
		}
	})
}

func TestExtraHeaderSent(t *testing.T) {
	var saw http.Header
	as := newTestAS(t, func(w http.ResponseWriter, r *http.Request) {
		saw = r.Header.Clone()
		okAnswer()(w, r)
	})
	req := basicRequest(as.endpoint(t))
	req.Header = http.Header{"DPoP": {"eyJ.proof.sig"}, "X-Extra": {"a", "b"}}
	if _, err := RequestToken(context.Background(), as.srv.Client(), req); err != nil {
		t.Fatalf("RequestToken: %v", err)
	}
	if saw.Get("Dpop") != "eyJ.proof.sig" || len(saw.Values("X-Extra")) != 2 {
		t.Fatalf("extra headers not sent: %v", saw)
	}
	if !strings.HasPrefix(saw.Get("Authorization"), "Basic ") || saw.Get("Accept") != "application/json" {
		t.Fatalf("owned headers disturbed: %v", saw)
	}
	if len(req.Header) != 2 {
		t.Fatalf("caller's Header mutated: %v", req.Header)
	}
}

func TestDPoPNonce(t *testing.T) {
	answer := func(status int, nonce, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if nonce != "" {
				w.Header().Set("DPoP-Nonce", nonce)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	as := newTestAS(t, answer(http.StatusOK, "eyJ7S_zG.eyJH0-Z.HX4w-7v", `{"access_token":"x","token_type":"DPoP"}`))
	tr, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
	if err != nil || tr.DPoPNonce != "eyJ7S_zG.eyJH0-Z.HX4w-7v" {
		t.Fatalf("200: DPoPNonce = %q, err = %v", tr.DPoPNonce, err)
	}
	as = newTestAS(t, answer(http.StatusBadRequest, "n-0S6_WzA2Mj", `{"error":"use_dpop_nonce"}`))
	_, err = RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
	if e := asError(t, err); e.DPoPNonce != "n-0S6_WzA2Mj" || e.Code != "use_dpop_nonce" {
		t.Fatalf("400: DPoPNonce/Code = %q/%q", e.DPoPNonce, e.Code)
	}
	for _, bad := range []string{`has"quote`, "has space", strings.Repeat("n", 1025)} {
		as = newTestAS(t, answer(http.StatusOK, bad, `{"access_token":"x","token_type":"DPoP"}`))
		tr, err = RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		if err != nil || tr.DPoPNonce != "" {
			t.Errorf("invalid nonce %.20q: DPoPNonce = %q, err = %v", bad, tr.DPoPNonce, err)
		}
	}
}

// TestStrictTokenSyntax: RFC 6749 Appendix A character sets.
func TestStrictTokenSyntax(t *testing.T) {
	refused := map[string]string{
		"CRLF in access_token":       `{"access_token":"tok\r\nX-Injected: 1","token_type":"Bearer"}`,
		"NUL in access_token":        `{"access_token":"tok\u0000","token_type":"Bearer"}`,
		"bidi in access_token":       `{"access_token":"tok‮","token_type":"Bearer"}`,
		"non-ASCII in access_token":  `{"access_token":"tök","token_type":"Bearer"}`,
		"space in token_type":        `{"access_token":"tok","token_type":"Bear er"}`,
		"BEL in token_type":          `{"access_token":"tok","token_type":"Bearer\u0007"}`,
		"LF in refresh_token":        `{"access_token":"tok","token_type":"Bearer","refresh_token":"r\n"}`,
		"control in id_token":        `{"access_token":"tok","token_type":"Bearer","id_token":"a\tb"}`,
		"quote in scope":             `{"access_token":"tok","token_type":"Bearer","scope":"a \"b"}`,
		"backslash in scope":         `{"access_token":"tok","token_type":"Bearer","scope":"a\\b"}`,
		"space in issued_token_type": `{"access_token":"tok","token_type":"Bearer","issued_token_type":"urn: x"}`,
	}
	for name, body := range refused {
		as := newTestAS(t, jsonAnswer(http.StatusOK, body))
		_, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
		if e := asError(t, err); e.Kind != KindMalformed {
			t.Errorf("%s: Kind = %q, want malformed", name, e.Kind)
		}
	}
	accepted := `{"access_token":"a b~!#$%&'()*+,-./:;<=>?@[\\]^_` + "`" + `{|}","token_type":"urn:ietf:params:oauth:token-type:jwt","scope":"a b:c"}`
	as := newTestAS(t, jsonAnswer(http.StatusOK, accepted))
	tr, err := RequestToken(context.Background(), as.srv.Client(), basicRequest(as.endpoint(t)))
	if err != nil || !strings.HasPrefix(tr.AccessToken, "a b~") {
		t.Fatalf("every VSCHAR should be accepted: %v", err)
	}
}

func TestMarshalJSONRedacts(t *testing.T) {
	req := basicRequest(&url.URL{Scheme: "https", Host: "auth.example.com", Path: "/token", RawQuery: "q=QUERYCANARY"})
	req.Form.Set("refresh_token", canaryRefresh)
	req.Header = http.Header{"Dpop": {canaryToken}}
	resp := TokenResponse{AccessToken: canaryToken, RefreshToken: canaryRefresh, IDToken: canaryIDToken, TokenType: "Bearer"}
	for _, v := range []any{req, &req, resp, &resp, struct{ R TokenRequest }{req}} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		assertNoCanary(t, fmt.Sprintf("json of %T", v), string(b))
		if strings.Contains(string(b), "QUERYCANARY") {
			t.Errorf("json of %T carries the query: %s", v, b)
		}
	}
}

// TestDribbledBodyHonorsDeadline: a 2xx body dribbled below the cap ends at
// the context deadline.
func TestDribbledBodyHonorsDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	as := newTestAS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"access_token":"`)
		bw := bufio.NewWriter(w)
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-release:
				return
			case <-tick.C:
				_, _ = bw.WriteString("a")
				_ = bw.Flush()
				w.(http.Flusher).Flush()
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := RequestToken(ctx, as.srv.Client(), basicRequest(as.endpoint(t)))
	if e := asError(t, err); e.Kind != KindTransport || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Kind = %q, err = %v", e.Kind, err)
	}
}

// TestDefaultTimeoutApplied: with no context deadline and no Client.Timeout,
// defaultTimeout bounds the exchange.
func TestDefaultTimeoutApplied(t *testing.T) {
	saved := defaultTimeout
	defaultTimeout = 200 * time.Millisecond
	t.Cleanup(func() { defaultTimeout = saved })
	release := make(chan struct{})
	defer close(release)
	as := newTestAS(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	start := time.Now()
	_, err := RequestToken(context.Background(), &http.Client{}, basicRequest(as.endpoint(t)))
	e := asError(t, err)
	if e.Kind != KindTransport || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Kind = %q, err = %v", e.Kind, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %v", d)
	}

	// A client Timeout, or a context deadline, takes over from the default.
	_, err = RequestToken(context.Background(), &http.Client{Timeout: 600 * time.Millisecond}, basicRequest(as.endpoint(t)))
	if d := time.Since(start); d < 700*time.Millisecond || err == nil {
		t.Fatalf("a client Timeout did not replace the default: %v after %v", err, d)
	}
}
