// Package oauth is a small RFC 6749 token-endpoint client: one POST to a
// token endpoint with client authentication (§2.3.1), and a strict parse of
// the §5.1 success or §5.2 error response.
//
// It holds no policy: which grant, which form keys, whether a token_type is
// acceptable, how long to cache, and whether to retry are the caller's. It
// never follows a redirect, reads at most MaxResponseBytes of a response, and
// never puts the client secret or a token in an error, a formatted value or
// a log value.
//
// TokenRequest, TokenResponse and Error implement fmt.Formatter and
// slog.LogValuer with every secret redacted, so every fmt verb is safe
// except %p on a non-pointer (which go vet flags). fmt cannot call those
// methods on a value held in an unexported struct field, so never keep a
// TokenRequest or TokenResponse in an unexported field of a struct that may
// be printed.
package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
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

const (
	// MaxResponseBytes caps how much of a token-endpoint response is read.
	MaxResponseBytes = 64 << 10
	// MaxExpiresIn is the largest expires_in accepted: one year, in seconds.
	MaxExpiresIn = 31536000
	// DefaultTimeout bounds an exchange whose context has no deadline and
	// whose client has no Timeout.
	DefaultTimeout = 30 * time.Second
)

// TokenRequest is one token-endpoint call.
type TokenRequest struct {
	// Endpoint is the absolute http(s) token endpoint. It must carry no
	// userinfo or fragment. A query is kept verbatim on the wire (RFC 6749
	// §3.2) but never appears in an error or a formatted value.
	Endpoint *url.URL
	// AuthMethod is AuthClientSecretBasic, AuthClientSecretPost or AuthNone.
	AuthMethod string
	// ClientID is the client identifier: non-empty, no control characters.
	ClientID string
	// Secret is the client secret: required for the two client_secret
	// methods, refused for AuthNone. RequestToken never retains it; the
	// caller owns (and may zero) the slice.
	Secret []byte `json:"-"`
	// Form holds grant_type and the grant's parameters, sent exactly as
	// given (only configured keys). It must not carry client_id or
	// client_secret; those come from AuthMethod. RequestToken does not
	// modify it. Token-bearing values (refresh_token, subject_token, ...)
	// are treated as credentials: an error never echoes them.
	Form url.Values
	// Header holds extra request headers, e.g. an RFC 9449 DPoP proof, sent
	// as given. It must not set a header this package owns (Authorization,
	// Content-Type, Accept, Content-Length, Host, Cookie, Transfer-Encoding),
	// and no value may contain a control character. Header values are not
	// treated as credentials (an error does not check for an echo of them);
	// a DPoP proof is per request and public. Revisit with P6.2.
	Header http.Header
}

// String renders the request without the secret, the endpoint's query, the
// form values or the extra header values.
func (r TokenRequest) String() string {
	return fmt.Sprintf("oauth.TokenRequest{Endpoint: %s, AuthMethod: %s, ClientID: %s, Secret: %s, FormKeys: %v, HeaderNames: %v}",
		endpointString(r.Endpoint), strconv.Quote(r.AuthMethod), strconv.Quote(r.ClientID), secretMarker(r.Secret),
		sortedKeys(r.Form), sortedKeys(r.Header))
}

// Format prints String() for every verb (%q quotes it) except %p on a
// non-pointer, which go vet flags.
func (r TokenRequest) Format(f fmt.State, verb rune) { formatSafe(f, verb, r.String()) }

// LogValue keeps slog from printing the secret.
func (r TokenRequest) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("endpoint", endpointString(r.Endpoint)),
		slog.String("auth_method", r.AuthMethod),
		slog.String("client_id", r.ClientID),
		slog.String("secret", secretMarker(r.Secret)),
		slog.Any("form_keys", sortedKeys(r.Form)),
		slog.Any("header_names", sortedKeys(r.Header)),
	)
}

// MarshalJSON keeps encoding/json (and slog's JSON handler, for a nested
// value) from printing the secret, the query, form values or header values.
func (r TokenRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"endpoint":     endpointString(r.Endpoint),
		"auth_method":  r.AuthMethod,
		"client_id":    r.ClientID,
		"secret":       secretMarker(r.Secret),
		"form_keys":    sortedKeys(r.Form),
		"header_names": sortedKeys(r.Header),
	})
}

// TokenResponse is a parsed RFC 6749 §5.1 success response. TokenType is
// returned verbatim; the caller decides what it accepts.
type TokenResponse struct {
	AccessToken     string `json:"-"`
	TokenType       string
	Scope           string
	RefreshToken    string `json:"-"`
	IDToken         string `json:"-"` // OpenID Connect id_token, when sent
	IssuedTokenType string
	// ExpiresIn is in seconds, 1..MaxExpiresIn, or 0 when the server sent
	// none.
	ExpiresIn int64
	// DPoPNonce is the response's DPoP-Nonce header (RFC 9449 §8), when it
	// is a valid nonce.
	DPoPNonce string
	// ReceivedAt is when the response headers arrived: the issued_at to
	// count ExpiresIn from.
	ReceivedAt time.Time
}

// String renders the response without the access, refresh or ID token.
func (r TokenResponse) String() string {
	return fmt.Sprintf("oauth.TokenResponse{AccessToken: %s, TokenType: %s, Scope: %s, RefreshToken: %s, IDToken: %s, IssuedTokenType: %s, ExpiresIn: %d, DPoPNonce: %s, ReceivedAt: %s}",
		secretMarker([]byte(r.AccessToken)), strconv.Quote(r.TokenType), strconv.Quote(r.Scope),
		secretMarker([]byte(r.RefreshToken)), secretMarker([]byte(r.IDToken)), strconv.Quote(r.IssuedTokenType),
		r.ExpiresIn, strconv.Quote(r.DPoPNonce), r.ReceivedAt.Format(time.RFC3339))
}

// Format prints String() for every verb (%q quotes it) except %p on a
// non-pointer, which go vet flags.
func (r TokenResponse) Format(f fmt.State, verb rune) { formatSafe(f, verb, r.String()) }

// LogValue keeps slog from printing a token.
func (r TokenResponse) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("access_token", secretMarker([]byte(r.AccessToken))),
		slog.String("token_type", r.TokenType),
		slog.String("scope", r.Scope),
		slog.String("refresh_token", secretMarker([]byte(r.RefreshToken))),
		slog.String("id_token", secretMarker([]byte(r.IDToken))),
		slog.String("issued_token_type", r.IssuedTokenType),
		slog.Int64("expires_in", r.ExpiresIn),
		slog.String("dpop_nonce", r.DPoPNonce),
		slog.Time("received_at", r.ReceivedAt),
	)
}

// MarshalJSON keeps encoding/json from printing a token. A cache that must
// store the token uses a type of its own.
func (r TokenResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"access_token":      secretMarker([]byte(r.AccessToken)),
		"token_type":        r.TokenType,
		"scope":             r.Scope,
		"refresh_token":     secretMarker([]byte(r.RefreshToken)),
		"id_token":          secretMarker([]byte(r.IDToken)),
		"issued_token_type": r.IssuedTokenType,
		"expires_in":        r.ExpiresIn,
		"dpop_nonce":        r.DPoPNonce,
		"received_at":       r.ReceivedAt,
	})
}

// RequestToken POSTs r to its token endpoint through hc and parses the
// response. hc's transport (CA pool, proxy) is used as is; its redirect
// policy is not: a 3xx is returned as a KindRedirect error.
//
// ctx should carry a deadline; it bounds the whole exchange, body included.
// When ctx has none and hc.Timeout is 0, DefaultTimeout applies. Every error
// is an *Error.
func RequestToken(ctx context.Context, hc *http.Client, r TokenRequest) (TokenResponse, error) {
	if r.Form.Get("grant_type") == "" {
		return TokenResponse{}, &Error{Kind: KindRequest, Endpoint: endpointString(r.Endpoint), detail: "the form has no grant_type"}
	}
	ex, err := post(ctx, hc, postRequest{
		endpoint:   r.Endpoint,
		authMethod: r.AuthMethod,
		clientID:   r.ClientID,
		secret:     r.Secret,
		form:       r.Form,
		header:     r.Header,
	})
	if err != nil {
		return TokenResponse{}, err
	}
	tr, detail := parseTokenResponse(ex.body)
	if detail != "" {
		return TokenResponse{}, &Error{Kind: KindMalformed, Endpoint: ex.endpoint, HTTPStatus: ex.status, DPoPNonce: ex.dpopNonce, detail: detail}
	}
	tr.DPoPNonce = ex.dpopNonce
	tr.ReceivedAt = ex.receivedAt
	return tr, nil
}

// String-field syntax (RFC 6749 Appendix A).
var (
	// VSCHAR = %x20-7E: access_token (A.12), refresh_token (A.17), and an
	// id_token (a JWT is narrower still).
	vschar = func(r rune) bool { return r >= 0x20 && r <= 0x7e }
	// token_type (A.13) is a type-name or a URI-reference, issued_token_type
	// (RFC 8693) a URI: printable ASCII without space.
	visible = func(r rune) bool { return r >= 0x21 && r <= 0x7e }
	// scope (A.4): NQCHAR scope-tokens separated by spaces.
	scopeChar = func(r rune) bool { return r == ' ' || (visible(r) && r != '"' && r != '\\') }
)

func parseTokenResponse(body []byte) (TokenResponse, string) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return TokenResponse{}, "the body is not a JSON object"
	}
	var tr TokenResponse
	for _, f := range []struct {
		name     string
		dst      *string
		required bool
		ok       func(rune) bool
	}{
		{"access_token", &tr.AccessToken, true, vschar},
		{"token_type", &tr.TokenType, true, visible},
		{"scope", &tr.Scope, false, scopeChar},
		{"refresh_token", &tr.RefreshToken, false, vschar},
		{"id_token", &tr.IDToken, false, vschar},
		{"issued_token_type", &tr.IssuedTokenType, false, visible},
	} {
		raw, present := fields[f.name]
		if !present || string(raw) == "null" {
			if f.required {
				return TokenResponse{}, f.name + " is missing"
			}
			continue
		}
		if err := json.Unmarshal(raw, f.dst); err != nil {
			return TokenResponse{}, f.name + " is not a string"
		}
		if f.required && *f.dst == "" {
			return TokenResponse{}, f.name + " is empty"
		}
		if strings.ContainsFunc(*f.dst, func(r rune) bool { return !f.ok(r) }) {
			return TokenResponse{}, f.name + " contains a character RFC 6749 does not allow"
		}
	}
	if raw, ok := fields["expires_in"]; ok && string(raw) != "null" {
		n, ok := parseExpiresIn(raw)
		if !ok {
			return TokenResponse{}, fmt.Sprintf("expires_in is not an integer from 1 to %d", MaxExpiresIn)
		}
		tr.ExpiresIn = n
	}
	return tr, ""
}

// parseExpiresIn accepts an integer from 1 to MaxExpiresIn, as a JSON number
// or, for interop, a string of ASCII digits.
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
	if err != nil || n < 1 || n > MaxExpiresIn {
		return 0, false
	}
	return n, true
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

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
