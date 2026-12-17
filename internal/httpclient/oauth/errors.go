package oauth

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ErrorKind classifies a RequestToken failure.
type ErrorKind string

const (
	// KindRequest: the TokenRequest (or the client) was invalid; nothing was
	// sent.
	KindRequest ErrorKind = "request"
	// KindTransport: the exchange did not complete (DNS, TCP, TLS, a proxy,
	// or the context's deadline or cancellation). Err holds the cause.
	KindTransport ErrorKind = "transport"
	// KindRedirect: the endpoint answered 3xx. Redirects are never followed.
	KindRedirect ErrorKind = "redirect"
	// KindOAuth: the endpoint answered an RFC 6749 §5.2 error response; Code
	// and Description are set.
	KindOAuth ErrorKind = "oauth"
	// KindHTTP: the endpoint answered a non-2xx status without an RFC 6749
	// error body.
	KindHTTP ErrorKind = "http"
	// KindMalformed: a 2xx whose body is not a valid RFC 6749 §5.1 token
	// response.
	KindMalformed ErrorKind = "malformed"
	// KindOversize: the body exceeded MaxResponseBytes.
	KindOversize ErrorKind = "oversize"
)

// MaxDescriptionRunes caps a sanitized error_description.
const MaxDescriptionRunes = 256

// MaxCodeBytes caps a sanitized error code.
const MaxCodeBytes = 64

// Error is every error RequestToken returns. It never holds the client
// secret, the Basic credential, a token, or any part of a response body other
// than the sanitized RFC 6749 §5.2 error and error_description.
type Error struct {
	Kind ErrorKind
	// Endpoint is the token endpoint as scheme://host/path (never userinfo,
	// query or fragment). Empty when the request had no usable endpoint.
	Endpoint string
	// HTTPStatus is the response status, or 0 when no response arrived.
	HTTPStatus int
	// Code is the RFC 6749 §5.2 "error" value (KindOAuth only), restricted to
	// the RFC's character set and at most MaxCodeBytes.
	Code string
	// Description is the sanitized "error_description" (KindOAuth only): one
	// line, control and format characters removed, at most
	// MaxDescriptionRunes runes.
	Description string
	// RetryAfter is the response's Retry-After (delay-seconds or HTTP-date),
	// or 0 when absent, invalid or in the past.
	RetryAfter time.Duration
	// Err is the underlying cause for KindTransport, nil otherwise.
	Err error

	detail string // fixed text for KindRequest and KindMalformed; never a value
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("oauth: ")
	switch e.Kind {
	case KindRequest:
		b.WriteString("invalid token request")
		if e.Endpoint != "" {
			fmt.Fprintf(&b, " for %s", e.Endpoint)
		}
		if e.detail != "" {
			b.WriteString(": ")
			b.WriteString(e.detail)
		}
	case KindTransport:
		fmt.Fprintf(&b, "token request to %s failed", e.Endpoint)
		if e.Err != nil {
			b.WriteString(": ")
			b.WriteString(e.Err.Error())
		}
	case KindRedirect:
		fmt.Fprintf(&b, "token endpoint %s answered HTTP %d, a redirect; redirects are not followed", e.Endpoint, e.HTTPStatus)
	case KindOAuth:
		fmt.Fprintf(&b, "token endpoint %s refused the request: %s (HTTP %d)", e.Endpoint, e.Code, e.HTTPStatus)
		if e.Description != "" {
			b.WriteString(": ")
			b.WriteString(e.Description)
		}
	case KindOversize:
		fmt.Fprintf(&b, "token endpoint %s answered HTTP %d with a body over %d bytes", e.Endpoint, e.HTTPStatus, MaxResponseBytes)
	case KindMalformed:
		fmt.Fprintf(&b, "token endpoint %s answered HTTP %d with an invalid token response", e.Endpoint, e.HTTPStatus)
		if e.detail != "" {
			b.WriteString(": ")
			b.WriteString(e.detail)
		}
	default: // KindHTTP
		fmt.Fprintf(&b, "token endpoint %s answered HTTP %d", e.Endpoint, e.HTTPStatus)
	}
	if e.RetryAfter > 0 {
		fmt.Fprintf(&b, "; retry after %s", e.RetryAfter)
	}
	return b.String()
}

// Unwrap returns the transport cause, so errors.Is(err,
// context.DeadlineExceeded) holds for a deadline.
func (e *Error) Unwrap() error { return e.Err }

// redactor removes every rendering of the client secret that an echoing
// server could plausibly send back: the raw secret, its form-urlencoded form
// and the base64 Basic credential.
type redactor []string

func newRedactor(clientID string, secret []byte) redactor {
	if len(secret) == 0 {
		return nil
	}
	s := string(secret)
	return redactor{
		basicCredential(clientID, secret),
		formEncode(s),
		s,
	}
}

const redacted = "[redacted]"

func (r redactor) apply(s string) string {
	for _, v := range r {
		if v != "" {
			s = strings.ReplaceAll(s, v, redacted)
		}
	}
	return s
}

// sanitizeDescription makes an error_description safe to show on one line:
// invalid UTF-8, control and format characters (bidi overrides included)
// become spaces, runs of whitespace collapse, the secret is redacted, and
// the result is cut to MaxDescriptionRunes runes.
func sanitizeDescription(s string, red redactor) string {
	s = strings.ToValidUTF8(s, " ")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	s = red.apply(s)
	if utf8.RuneCountInString(s) > MaxDescriptionRunes {
		runes := []rune(s)
		s = string(runes[:MaxDescriptionRunes])
	}
	return s
}

// sanitizeCode keeps only RFC 6749 §5.2's error character set
// (%x20-21 / %x23-5B / %x5D-7E), redacts the secret and caps the length.
func sanitizeCode(s string, red redactor) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(red.apply(s))
	if len(s) > MaxCodeBytes {
		s = s[:MaxCodeBytes]
	}
	return s
}
