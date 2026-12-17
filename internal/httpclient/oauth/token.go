// Package oauth is a small RFC 6749 token-endpoint client: one POST to a
// token endpoint with client authentication (§2.3.1), and a strict parse of
// the §5.1 success or §5.2 error response.
//
// It holds no policy: which grant, which form keys, whether a token_type is
// acceptable, how long to cache, and whether to retry are the caller's. It
// never follows a redirect, reads at most MaxResponseBytes of a response, and
// never puts the client secret or a token in an error, a String() or a log
// value.
package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Client authentication methods (RFC 7591 §2 token_endpoint_auth_method
// names).
const (
	// AuthClientSecretBasic sends HTTP Basic with the client id and secret
	// each form-urlencoded first (RFC 6749 §2.3.1).
	AuthClientSecretBasic = "client_secret_basic"
	// AuthClientSecretPost sends client_id and client_secret in the body.
	AuthClientSecretPost = "client_secret_post"
	// AuthNone sends client_id in the body and no secret (a public client).
	AuthNone = "none"
)

// MaxResponseBytes caps how much of a token-endpoint response is read.
const MaxResponseBytes = 64 << 10

// TokenRequest is one token-endpoint call.
type TokenRequest struct {
	// Endpoint is the absolute http(s) token endpoint. It must carry no
	// userinfo, query or fragment.
	Endpoint *url.URL
	// AuthMethod is AuthClientSecretBasic, AuthClientSecretPost or AuthNone.
	AuthMethod string
	// ClientID is the client identifier: non-empty, no control characters.
	ClientID string
	// Secret is the client secret: required for the two client_secret
	// methods, refused for AuthNone. RequestToken never retains it; the
	// caller owns (and may zero) the slice. Not serializable.
	Secret []byte `json:"-"` //nolint:gosec // G117: the secret field is the point; String, GoString and LogValue redact it
	// Form holds grant_type and the grant's parameters, sent exactly as
	// given (only configured keys). It must not carry client_id or
	// client_secret; those come from AuthMethod. RequestToken does not
	// modify it.
	Form url.Values
}

// String renders the request without the secret.
func (r TokenRequest) String() string {
	return fmt.Sprintf("oauth.TokenRequest{Endpoint: %s, AuthMethod: %s, ClientID: %s, Secret: %s, FormKeys: %v}",
		endpointString(r.Endpoint), r.AuthMethod, strconv.Quote(r.ClientID), secretMarker(r.Secret), formKeys(r.Form))
}

// GoString keeps %#v from printing the secret.
func (r TokenRequest) GoString() string { return r.String() }

// LogValue keeps slog from printing the secret.
func (r TokenRequest) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("endpoint", endpointString(r.Endpoint)),
		slog.String("auth_method", r.AuthMethod),
		slog.String("client_id", r.ClientID),
		slog.String("secret", secretMarker(r.Secret)),
		slog.Any("form_keys", formKeys(r.Form)),
	)
}

// TokenResponse is a parsed RFC 6749 §5.1 success response. TokenType is
// returned verbatim; the caller decides what it accepts. ExpiresIn is in
// seconds, 0 when the server sent none. The two tokens are not
// serializable; String, GoString and LogValue redact them.
type TokenResponse struct {
	AccessToken     string `json:"-"` //nolint:gosec // G117: the token field is the point; redacted in every rendering
	TokenType       string
	Scope           string
	RefreshToken    string `json:"-"` //nolint:gosec // G117: as AccessToken
	IssuedTokenType string
	ExpiresIn       int64
}

// String renders the response without the access or refresh token.
func (r TokenResponse) String() string {
	return fmt.Sprintf("oauth.TokenResponse{AccessToken: %s, TokenType: %s, Scope: %s, RefreshToken: %s, IssuedTokenType: %s, ExpiresIn: %d}",
		secretMarker([]byte(r.AccessToken)), strconv.Quote(r.TokenType), strconv.Quote(r.Scope),
		secretMarker([]byte(r.RefreshToken)), strconv.Quote(r.IssuedTokenType), r.ExpiresIn)
}

// GoString keeps %#v from printing a token.
func (r TokenResponse) GoString() string { return r.String() }

// LogValue keeps slog from printing a token.
func (r TokenResponse) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("access_token", secretMarker([]byte(r.AccessToken))),
		slog.String("token_type", r.TokenType),
		slog.String("scope", r.Scope),
		slog.String("refresh_token", secretMarker([]byte(r.RefreshToken))),
		slog.String("issued_token_type", r.IssuedTokenType),
		slog.Int64("expires_in", r.ExpiresIn),
	)
}

// RequestToken POSTs r to its token endpoint through hc and parses the
// response. hc's transport (CA pool, proxy) is used as is; its redirect
// policy is not: a 3xx is returned as a KindRedirect error. ctx bounds the
// whole exchange, body included. Every error is an *Error.
func RequestToken(ctx context.Context, hc *http.Client, r TokenRequest) (TokenResponse, error) {
	if err := validate(hc, r); err != nil {
		return TokenResponse{}, err
	}
	endpoint := endpointString(r.Endpoint)
	red := newRedactor(r.ClientID, r.Secret)

	form := make(url.Values, len(r.Form)+2)
	for k, v := range r.Form {
		form[k] = append([]string(nil), v...)
	}
	switch r.AuthMethod {
	case AuthClientSecretPost:
		form.Set("client_id", r.ClientID)
		form.Set("client_secret", string(r.Secret))
	case AuthNone:
		form.Set("client_id", r.ClientID)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Endpoint.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return TokenResponse{}, &Error{Kind: KindRequest, Endpoint: endpoint, detail: "cannot build the request"}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if r.AuthMethod == AuthClientSecretBasic {
		req.Header.Set("Authorization", "Basic "+basicCredential(r.ClientID, r.Secret))
	}

	// A shallow copy keeps the caller's transport, jar and timeout, and
	// replaces only the redirect policy, without touching the caller's
	// client.
	noRedirect := *hc
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// G704: the endpoint is the caller's configured token endpoint, validated
	// above; this package exists to POST to it.
	resp, err := noRedirect.Do(req) //nolint:gosec // G704: see above
	if err != nil {
		return TokenResponse{}, &Error{Kind: KindTransport, Endpoint: endpoint, Err: transportCause(err)}
	}
	defer func() { _ = resp.Body.Close() }()

	status := resp.StatusCode
	var retryAfter time.Duration
	if status < 200 || status > 299 {
		retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	if status >= 300 && status <= 399 {
		return TokenResponse{}, &Error{Kind: KindRedirect, Endpoint: endpoint, HTTPStatus: status, RetryAfter: retryAfter}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return TokenResponse{}, &Error{Kind: KindTransport, Endpoint: endpoint, HTTPStatus: status, Err: transportCause(err)}
	}
	if len(body) > MaxResponseBytes {
		return TokenResponse{}, &Error{Kind: KindOversize, Endpoint: endpoint, HTTPStatus: status, RetryAfter: retryAfter}
	}

	if status >= 200 && status <= 299 {
		tr, detail := parseSuccess(body)
		if detail != "" {
			return TokenResponse{}, &Error{Kind: KindMalformed, Endpoint: endpoint, HTTPStatus: status, detail: detail}
		}
		return tr, nil
	}

	e := &Error{Kind: KindHTTP, Endpoint: endpoint, HTTPStatus: status, RetryAfter: retryAfter}
	if code, desc, ok := parseOAuthError(body); ok {
		if c := sanitizeCode(code, red); c != "" {
			e.Kind = KindOAuth
			e.Code = c
			e.Description = sanitizeDescription(desc, red)
		}
	}
	return TokenResponse{}, e
}

func validate(hc *http.Client, r TokenRequest) *Error {
	bad := func(detail string) *Error {
		return &Error{Kind: KindRequest, Endpoint: endpointString(r.Endpoint), detail: detail}
	}
	if hc == nil {
		return bad("no HTTP client")
	}
	u := r.Endpoint
	switch {
	case u == nil:
		return bad("no token endpoint")
	case u.Scheme != "https" && u.Scheme != "http":
		return bad("the token endpoint must be an absolute http or https URL")
	case u.Host == "" || u.Opaque != "":
		return bad("the token endpoint must be an absolute http or https URL")
	case u.User != nil:
		return bad("the token endpoint must not carry userinfo")
	case u.RawQuery != "" || u.ForceQuery:
		return bad("the token endpoint must not carry a query string")
	case u.Fragment != "" || u.RawFragment != "":
		return bad("the token endpoint must not carry a fragment")
	}
	switch r.AuthMethod {
	case AuthClientSecretBasic, AuthClientSecretPost:
		if len(r.Secret) == 0 {
			return bad(r.AuthMethod + " needs a client secret")
		}
	case AuthNone:
		if len(r.Secret) != 0 {
			return bad("auth method none takes no client secret")
		}
	case "":
		return bad("no client authentication method")
	default:
		return bad(fmt.Sprintf("client authentication method %q is not supported", sanitizeCode(r.AuthMethod, nil)))
	}
	if r.ClientID == "" {
		return bad("no client_id")
	}
	if strings.ContainsFunc(r.ClientID, unicode.IsControl) {
		return bad("client_id contains a control character")
	}
	if r.Form.Get("grant_type") == "" {
		return bad("the form has no grant_type")
	}
	if r.Form.Has("client_id") || r.Form.Has("client_secret") {
		return bad("the form must not carry client_id or client_secret; they come from the auth method")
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

// transportCause keeps a deadline or cancellation recognizable through
// errors.Is while dropping the request URL that *url.Error carries (the
// Error already names the endpoint).
func transportCause(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err
	}
	return err
}

func parseSuccess(body []byte) (TokenResponse, string) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return TokenResponse{}, "the body is not a JSON object"
	}
	var tr TokenResponse
	strField := func(name string, dst *string, required bool) string {
		raw, ok := fields[name]
		if !ok || string(raw) == "null" {
			if required {
				return name + " is missing"
			}
			return ""
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return name + " is not a string"
		}
		if required && *dst == "" {
			return name + " is empty"
		}
		return ""
	}
	for _, f := range []struct {
		name     string
		dst      *string
		required bool
	}{
		{"access_token", &tr.AccessToken, true},
		{"token_type", &tr.TokenType, true},
		{"scope", &tr.Scope, false},
		{"refresh_token", &tr.RefreshToken, false},
		{"issued_token_type", &tr.IssuedTokenType, false},
	} {
		if d := strField(f.name, f.dst, f.required); d != "" {
			return TokenResponse{}, d
		}
	}
	if raw, ok := fields["expires_in"]; ok && string(raw) != "null" {
		n, ok := parseExpiresIn(raw)
		if !ok {
			return TokenResponse{}, "expires_in is not a positive integer"
		}
		tr.ExpiresIn = n
	}
	return tr, ""
}

// parseExpiresIn accepts a positive JSON integer, or a string of ASCII
// digits for interop.
func parseExpiresIn(raw json.RawMessage) (int64, bool) {
	s := string(raw)
	if strings.HasPrefix(s, `"`) {
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, false
		}
	}
	if s == "" || strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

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
// HTTP-date. Anything invalid, negative or in the past is 0.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if !strings.ContainsFunc(v, func(r rune) bool { return r < '0' || r > '9' }) {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n > int64(1<<62)/int64(time.Second) {
			return 0
		}
		return time.Duration(n) * time.Second
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return 0
	}
	if d := t.Sub(now); d > 0 {
		return d.Round(time.Second)
	}
	return 0
}

// endpointString is scheme://host/path, never userinfo, query or fragment.
func endpointString(u *url.URL) string {
	if u == nil {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
}

func secretMarker(b []byte) string {
	if len(b) == 0 {
		return "<empty>"
	}
	return "<redacted>"
}

func formKeys(f url.Values) []string {
	return slices.Sorted(maps.Keys(f))
}
