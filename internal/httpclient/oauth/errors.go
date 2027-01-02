package oauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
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
	// a response that is not valid HTTP, or the context's deadline or
	// cancellation). errors.Is sees the cause. When the cause's text was
	// withheld, only errors.Is reaches it (errors.As does not), so match
	// transport failures with sentinels such as context.DeadlineExceeded.
	KindTransport ErrorKind = "transport"
	// KindRedirect: the endpoint answered 3xx. Redirects are never followed.
	KindRedirect ErrorKind = "redirect"
	// KindOAuth: the endpoint answered an RFC 6749 §5.2 error response.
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

// MaxRetryAfter is the largest RetryAfter reported; a larger Retry-After
// saturates to it.
const MaxRetryAfter = time.Duration(1<<63 - 1)

// Error is every error RequestToken returns. It never holds the client
// secret, a token, or any part of a response body other than the sanitized
// RFC 6749 §5.2 error and error_description, and those are withheld
// entirely when they echo a credential.
//
// Error implements fmt.Formatter, so every verb prints Error() (except %p
// on a non-pointer, which go vet flags). Like
// TokenRequest and TokenResponse, it holds nothing secret, but do not rely on
// formatting a struct that embeds these types in an unexported field: fmt
// cannot call their methods there.
type Error struct {
	Kind ErrorKind
	// Endpoint is the token endpoint as scheme://host/path (never userinfo,
	// query or fragment). Empty when the request had no usable endpoint.
	Endpoint string
	// HTTPStatus is the response status, or 0 when no response arrived.
	HTTPStatus int
	// Code is the RFC 6749 §5.2 "error" value (KindOAuth only), restricted to
	// the RFC's character set and at most MaxCodeBytes. Empty when Withheld.
	Code string
	// Description is the sanitized "error_description" (KindOAuth only): one
	// line, control and format characters removed, valid UTF-8, at most
	// MaxDescriptionRunes runes. Empty when Withheld.
	Description string
	// Withheld reports that the server's error or error_description echoed
	// the client secret (or another credential of the request) in some form,
	// so the text was dropped instead of shown.
	Withheld bool
	// RetryAfterPresent reports that the response carried a valid
	// Retry-After (RFC 9110 §10.2.3). An absent or unparsable header leaves
	// it false.
	RetryAfterPresent bool
	// RetryAfter is the delay Retry-After asked for when RetryAfterPresent:
	// 0 for "0" or an HTTP-date not in the future, saturated at
	// MaxRetryAfter.
	RetryAfter time.Duration
	// DPoPNonce is the response's DPoP-Nonce header (RFC 9449 §8), when it
	// is a valid nonce, else empty.
	DPoPNonce string

	cause  error  // KindTransport only; its text is safe to show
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
		if e.cause != nil {
			b.WriteString(": ")
			b.WriteString(e.cause.Error())
		}
	case KindRedirect:
		fmt.Fprintf(&b, "token endpoint %s answered HTTP %d, a redirect; redirects are not followed", e.Endpoint, e.HTTPStatus)
	case KindOAuth:
		fmt.Fprintf(&b, "token endpoint %s refused the request", e.Endpoint)
		if e.Code != "" {
			fmt.Fprintf(&b, ": %s", e.Code)
		}
		fmt.Fprintf(&b, " (HTTP %d)", e.HTTPStatus)
		if e.Description != "" {
			b.WriteString(": ")
			b.WriteString(e.Description)
		}
		if e.Withheld {
			b.WriteString("; the error text echoed a credential and was withheld")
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
	if e.RetryAfterPresent {
		fmt.Fprintf(&b, "; retry after %s", e.RetryAfter)
	}
	return b.String()
}

// Unwrap returns the transport cause, so errors.Is(err,
// context.DeadlineExceeded) holds for a deadline.
func (e *Error) Unwrap() error { return e.cause }

// Format prints Error() for every verb (%q quotes it) except %p on a
// non-pointer, which go vet flags.
func (e Error) Format(f fmt.State, verb rune) { formatSafe(f, verb, e.Error()) }

func formatSafe(f fmt.State, verb rune, s string) {
	if verb == 'q' {
		s = fmt.Sprintf("%q", s)
	}
	_, _ = io.WriteString(f, s)
}

// withheldCause stands in for a transport error whose text could carry
// response bytes or a credential. errors.Is still sees the original (a
// deadline stays a deadline); errors.As does not, and its text does not
// travel.
type withheldCause struct {
	msg string
	err error
}

func (w *withheldCause) Error() string        { return w.msg }
func (w *withheldCause) Is(target error) bool { return errors.Is(w.err, target) }

// transportCause makes a transport failure safe to show. The *url.Error
// wrapper is dropped (it repeats the URL, query included). The text of an
// error of a kind not known to name only local facts (a malformed status or
// header line that a server may have filled with a token, a proxy's answer,
// a Proxy func or RoundTripper error) is withheld; so is any text that
// contains a credential of the request.
func transportCause(err error, red *redactor) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	if !describable(err) {
		return &withheldCause{msg: "the request failed (details withheld)", err: err}
	}
	if red.matches(err.Error()) {
		return &withheldCause{msg: "details withheld: they echoed a credential", err: err}
	}
	return err
}

// describable reports whether err is of a kind whose text names only local
// facts (addresses, certificates, timeouts), never response bytes.
func describable(err error) bool {
	var (
		opErr   *net.OpError
		dnsErr  *net.DNSError
		netErr  net.Error
		recErr  tls.RecordHeaderError
		verErr  *tls.CertificateVerificationError
		uaErr   x509.UnknownAuthorityError
		hostErr x509.HostnameError
		invErr  x509.CertificateInvalidError
	)
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, http.ErrSchemeMismatch):
		return true
	case errors.As(err, &opErr), errors.As(err, &dnsErr), errors.As(err, &recErr), errors.As(err, &verErr),
		errors.As(err, &uaErr), errors.As(err, &hostErr), errors.As(err, &invErr):
		return true
	case errors.As(err, &netErr) && netErr.Timeout():
		return true
	}
	return false
}

// redactor decides whether text a server sent back contains a credential of
// the request: the client secret, or a token-bearing form value. It looks
// for each credential raw, in the request's own encodings (base64 alone, and
// the Basic credential with and without padding), and inside the text after
// percent-decoding (either hex case, '+' or %20 for a space) and after
// dropping whitespace, control and format characters (a server that splits
// the secret with a NUL or a tab).
type redactor struct {
	exact    []string // looked for in every view
	squeezed []string // looked for in the squeezed views
}

func newRedactor(clientID string, secret []byte, formCreds []string) *redactor {
	r := &redactor{}
	add := func(s string) {
		if s == "" {
			return
		}
		r.exact = append(r.exact, s)
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			r.exact = append(r.exact, enc.EncodeToString([]byte(s)))
		}
		if q := squeeze(s); q != "" {
			r.squeezed = append(r.squeezed, q)
		}
	}
	if len(secret) > 0 {
		s := string(secret)
		add(s)
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			r.exact = append(r.exact,
				enc.EncodeToString([]byte(formEncode(clientID)+":"+formEncode(s))),
				enc.EncodeToString([]byte(clientID+":"+s)))
		}
	}
	for _, c := range formCreds {
		add(c)
	}
	return r
}

// matches reports whether text contains a credential in any view.
func (r *redactor) matches(text string) bool {
	if r == nil || (len(r.exact) == 0 && len(r.squeezed) == 0) || text == "" {
		return false
	}
	views := []string{text, percentDecode(text, true), percentDecode(text, false)}
	for _, v := range views {
		for _, n := range r.exact {
			if strings.Contains(v, n) {
				return true
			}
		}
	}
	// The squeezed views also catch an exact needle (a base64 form) that
	// the server split or line-wrapped.
	for _, v := range views {
		sv := squeeze(v)
		for _, n := range r.squeezed {
			if strings.Contains(sv, n) {
				return true
			}
		}
		for _, n := range r.exact {
			if strings.Contains(sv, n) {
				return true
			}
		}
	}
	return false
}

// percentDecode decodes every valid %XX (either case), leaves a malformed
// one as is, and with plus turns '+' into a space.
func percentDecode(s string, plus bool) string {
	if !strings.ContainsAny(s, "%+") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			b.WriteByte(unhex(s[i+1])<<4 | unhex(s[i+2]))
			i += 2
		case c == '+' && plus:
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isHex(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func unhex(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// squeeze drops whitespace, control and format characters.
func squeeze(s string) string {
	return strings.Map(func(r rune) rune {
		if isInvisible(r) {
			return -1
		}
		return r
	}, s)
}

func isInvisible(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.IsSpace(r) || r == utf8.RuneError
}

// sanitizeDescription makes an error_description safe to show on one line.
// The raw text is checked for a credential first; if one is there, in any
// form, the whole description is withheld (ok false). Otherwise invalid
// UTF-8, control and format characters (bidi overrides included) become
// spaces, runs of whitespace collapse, and the result is cut to
// MaxDescriptionRunes runes.
func sanitizeDescription(s string, red *redactor) (string, bool) {
	if red.matches(s) {
		return "", false
	}
	s = strings.ToValidUTF8(s, " ")
	s = strings.Map(func(r rune) rune {
		if isInvisible(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > MaxDescriptionRunes {
		s = string([]rune(s)[:MaxDescriptionRunes])
	}
	if red.matches(s) {
		return "", false
	}
	return s, true
}

// sanitizeCode keeps only RFC 6749 §5.2's error character set
// (%x20-21 / %x23-5B / %x5D-7E) and caps the length. A code that echoes a
// credential, raw or after filtering, is withheld (ok false).
func sanitizeCode(s string, red *redactor) (string, bool) {
	if red.matches(s) {
		return "", false
	}
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > MaxCodeBytes {
		s = s[:MaxCodeBytes]
	}
	if red.matches(s) {
		return "", false
	}
	return s, true
}
