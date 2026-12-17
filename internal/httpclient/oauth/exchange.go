package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// postRequest is one client-authenticated form POST to an authorization
// server endpoint. The token endpoint uses it; so can a sibling endpoint
// with the same client authentication and §5.2 error format (an RFC 8628
// device authorization endpoint, for one).
type postRequest struct {
	endpoint   *url.URL
	authMethod string
	clientID   string
	secret     []byte
	form       url.Values
	header     http.Header
}

// exchange is a 2xx answer to a postRequest, body read and capped.
type exchange struct {
	endpoint   string // endpointString of the request
	status     int
	body       []byte
	dpopNonce  string
	receivedAt time.Time
}

// credentialFormKeys are form keys whose values are credentials: a server
// error that echoes one is withheld, as for the client secret.
var credentialFormKeys = []string{
	"refresh_token", "subject_token", "actor_token", "assertion", "client_assertion",
	"code", "code_verifier", "device_code", "password",
}

// defaultTimeout is DefaultTimeout; a test shortens it.
var defaultTimeout = DefaultTimeout

// ownedHeaders are set by this package and cannot come from postRequest.header.
var ownedHeaders = []string{"Authorization", "Content-Type", "Accept", "Content-Length", "Host", "Cookie", "Transfer-Encoding"}

// post validates p, sends it through hc without following redirects, and
// returns the capped 2xx body. Every non-2xx outcome is an *Error: a
// redirect, an oversized body, an RFC 6749 §5.2 error, or a bare status.
func post(ctx context.Context, hc *http.Client, p postRequest) (exchange, *Error) {
	endpoint := endpointString(p.endpoint)
	if err := validatePost(hc, p); err != nil {
		return exchange{}, err
	}
	var creds []string
	for _, k := range credentialFormKeys {
		creds = append(creds, p.form[k]...)
	}
	red := newRedactor(p.clientID, p.secret, creds)

	form := make(url.Values, len(p.form)+2)
	for k, v := range p.form {
		form[k] = append([]string(nil), v...)
	}
	switch p.authMethod {
	case AuthClientSecretPost:
		form.Set("client_id", p.clientID)
		form.Set("client_secret", string(p.secret))
	case AuthNone:
		form.Set("client_id", p.clientID)
	}

	if _, ok := ctx.Deadline(); !ok && hc.Timeout == 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}
	// The query, if any, is kept verbatim (RFC 6749 §3.2).
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return exchange{}, &Error{Kind: KindRequest, Endpoint: endpoint, detail: "cannot build the request"}
	}
	// Extra header values are sent as given and are not added to the
	// redactor: a DPoP proof is public (P6.2 revisits this).
	for k, vs := range p.header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if p.authMethod == AuthClientSecretBasic {
		req.Header.Set("Authorization", "Basic "+basicCredential(p.clientID, p.secret))
	}

	// A shallow copy keeps the caller's transport, jar and timeout, and
	// replaces only the redirect policy, without touching the caller's
	// client.
	noRedirect := *hc
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// G704: the endpoint is the caller's configured endpoint, validated
	// above; this package exists to POST to it.
	resp, err := noRedirect.Do(req) //nolint:gosec // G704: see above
	if err != nil {
		return exchange{}, &Error{Kind: KindTransport, Endpoint: endpoint, cause: transportCause(err, red)}
	}
	defer func() { _ = resp.Body.Close() }()
	receivedAt := time.Now()

	status := resp.StatusCode
	nonce := parseDPoPNonce(resp.Header.Get("DPoP-Nonce"))
	fail := &Error{Endpoint: endpoint, HTTPStatus: status, DPoPNonce: nonce}
	if status < 200 || status > 299 {
		fail.RetryAfter, fail.RetryAfterPresent = parseRetryAfter(resp.Header.Get("Retry-After"), receivedAt)
	}
	if status >= 300 && status <= 399 {
		fail.Kind = KindRedirect
		return exchange{}, fail
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		fail.Kind, fail.cause = KindTransport, transportCause(err, red)
		return exchange{}, fail
	}
	if len(body) > MaxResponseBytes {
		fail.Kind = KindOversize
		return exchange{}, fail
	}
	if status >= 200 && status <= 299 {
		return exchange{endpoint: endpoint, status: status, body: body, dpopNonce: nonce, receivedAt: receivedAt}, nil
	}

	fail.Kind = KindHTTP
	if code, desc, ok := parseOAuthError(body); ok {
		c, codeOK := sanitizeCode(code, red)
		d, descOK := sanitizeDescription(desc, red)
		switch {
		case !codeOK || !descOK:
			fail.Kind, fail.Withheld = KindOAuth, true
			if codeOK {
				fail.Code = c
			}
		case c != "":
			fail.Kind, fail.Code, fail.Description = KindOAuth, c, d
		}
	}
	return exchange{}, fail
}

func validatePost(hc *http.Client, p postRequest) *Error {
	bad := func(detail string) *Error {
		return &Error{Kind: KindRequest, Endpoint: endpointString(p.endpoint), detail: detail}
	}
	if hc == nil {
		return bad("no HTTP client")
	}
	u := p.endpoint
	switch {
	case u == nil:
		return bad("no endpoint")
	case u.Scheme != "https" && u.Scheme != "http", u.Opaque != "":
		return bad("the endpoint must be an absolute http or https URL")
	case u.Hostname() == "":
		return bad("the endpoint has no host name")
	case u.User != nil:
		return bad("the endpoint must not carry userinfo")
	case u.Fragment != "" || u.RawFragment != "":
		return bad("the endpoint must not carry a fragment")
	}
	switch p.authMethod {
	case AuthClientSecretBasic, AuthClientSecretPost:
		if len(p.secret) == 0 {
			return bad(p.authMethod + " needs a client secret")
		}
	case AuthNone:
		if len(p.secret) != 0 {
			return bad("auth method none takes no client secret")
		}
	case "":
		return bad("no client authentication method")
	default:
		name := strings.Map(func(r rune) rune {
			if r <= 0x20 || r > 0x7e || r == '"' || r == '\\' {
				return -1
			}
			return r
		}, p.authMethod)
		if len(name) > MaxCodeBytes {
			name = name[:MaxCodeBytes]
		}
		return bad(fmt.Sprintf("client authentication method %q is not supported", name))
	}
	if p.clientID == "" {
		return bad("no client_id")
	}
	if strings.ContainsFunc(p.clientID, unicode.IsControl) {
		return bad("client_id contains a control character")
	}
	if p.form.Has("client_id") || p.form.Has("client_secret") {
		return bad("the form must not carry client_id or client_secret; they come from the auth method")
	}
	for k, vs := range p.header {
		for _, owned := range ownedHeaders {
			if http.CanonicalHeaderKey(k) == owned {
				return bad("the extra headers must not set " + owned)
			}
		}
		if k == "" || strings.ContainsFunc(k, func(r rune) bool { return r <= 0x20 || r > 0x7e || r == ':' }) {
			return bad("an extra header has an invalid name")
		}
		for _, v := range vs {
			if strings.ContainsFunc(v, unicode.IsControl) {
				return bad("extra header " + http.CanonicalHeaderKey(k) + " has a control character in its value")
			}
		}
	}
	return nil
}

// basicCredential is the RFC 6749 §2.3.1 Basic credential: the client id and
// the secret each application/x-www-form-urlencoded (Appendix B), joined with
// ':', then base64-encoded.
func basicCredential(clientID string, secret []byte) string {
	return base64.StdEncoding.EncodeToString([]byte(formEncode(clientID) + ":" + formEncode(string(secret))))
}

// formEncode is application/x-www-form-urlencoded for one value: space
// becomes '+', and every byte outside ALPHA / DIGIT / "-" / "." / "_" / "~"
// becomes %HH of its UTF-8 encoding.
func formEncode(s string) string { return url.QueryEscape(s) }

func parseOAuthError(body []byte) (code, desc string, ok bool) {
	var e struct {
		Error       json.RawMessage `json:"error"`
		Description json.RawMessage `json:"error_description"`
	}
	if json.Unmarshal(body, &e) != nil {
		return "", "", false
	}
	if json.Unmarshal(e.Error, &code) != nil || code == "" {
		return "", "", false
	}
	_ = json.Unmarshal(e.Description, &desc) // optional; a non-string is dropped
	return code, desc, true
}

// parseRetryAfter reads RFC 9110 §10.2.3 Retry-After: delay-seconds or an
// HTTP-date. present is false for an absent or invalid header. A delay too
// large for a time.Duration saturates at MaxRetryAfter; an HTTP-date not in
// the future is a present 0 (retry now).
func parseRetryAfter(v string, now time.Time) (d time.Duration, present bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if !strings.ContainsFunc(v, func(r rune) bool { return r < '0' || r > '9' }) {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n > int64(MaxRetryAfter/time.Second) {
			return MaxRetryAfter, true // all digits: only overflow fails
		}
		return time.Duration(n) * time.Second, true
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return 0, false
	}
	if d := t.Sub(now); d > 0 {
		return d.Round(time.Second), true
	}
	return 0, true
}

// parseDPoPNonce keeps a DPoP-Nonce (RFC 9449 §8: 1*NQCHAR) of at most 1024
// bytes, else "".
func parseDPoPNonce(v string) string {
	if v == "" || len(v) > 1024 || strings.ContainsFunc(v, func(r rune) bool { return r < 0x21 || r > 0x7e || r == '"' || r == '\\' }) {
		return ""
	}
	return v
}
