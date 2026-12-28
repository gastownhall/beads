package wire

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Challenge is one challenge parsed from a 401's WWW-Authenticate field
// (RFC 9110 §11.6.1, with the RFC 6750 §3 Bearer parameters and RFC 9728's
// resource_metadata pulled out by name).
//
// Every value is server-controlled and untrusted: it may name a scope or point
// at metadata, but nothing here acts on it. A provider that reads a Challenge
// must treat it as a hint, never as configuration. Each value is byte for byte
// what the server sent: one that is not clean text (invalid UTF-8, a control
// or format rune, a line or paragraph separator) is dropped, never cleaned.
type Challenge struct {
	// Scheme is the auth-scheme as the server spelled it; compare it with
	// strings.EqualFold.
	Scheme, Realm, Error, Scope, ResourceMetadata string
	// Params holds every auth-param with a clean value, names lowercased. A
	// dropped param still counts toward maxChallengeParams and the duplicate
	// check. A token68 challenge has none.
	Params map[string]string
}

// The parser's bounds. A challenge is read on every 401, before anything
// about the server is trusted, so it is bounded in total, per value and in
// parameter count; past any bound the whole field is treated as unparseable.
const (
	maxChallengeBytes      = 8 << 10
	maxChallengeValueBytes = 1 << 10
	maxChallengeParams     = 32
	maxChallenges          = 16
)

// ParseChallenges parses the values of every WWW-Authenticate field of a
// response, in order. Malformed or oversized input yields nil, never an error
// and never a partial result: a challenge is advisory, and a 401 without a
// usable one is still a 401.
func ParseChallenges(values []string) []Challenge {
	total := 0
	for _, v := range values {
		total += len(v)
	}
	if total == 0 || total > maxChallengeBytes {
		return nil
	}
	var out []Challenge
	for _, v := range values {
		cs, ok := parseChallengeField(v)
		if !ok {
			return nil
		}
		out = append(out, cs...)
		if len(out) > maxChallenges {
			return nil
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// challengeFrom picks the challenge a bearer credential answers to from a
// response's header: the first Bearer challenge, else the first challenge,
// else nil.
func challengeFrom(h http.Header) *Challenge {
	cs := ParseChallenges(h.Values("WWW-Authenticate"))
	if len(cs) == 0 {
		return nil
	}
	for i := range cs {
		if strings.EqualFold(cs[i].Scheme, "Bearer") {
			return &cs[i]
		}
	}
	return &cs[0]
}

// challengeScanner walks one field value.
type challengeScanner struct {
	s string
	i int
}

func (p *challengeScanner) eof() bool { return p.i >= len(p.s) }

func (p *challengeScanner) skipOWS() {
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t') {
		p.i++
	}
}

// skipListSeparators skips OWS and any run of empty list elements.
func (p *challengeScanner) skipListSeparators() {
	for {
		p.skipOWS()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		return
	}
}

func (p *challengeScanner) token() string {
	start := p.i
	for p.i < len(p.s) && isTchar(p.s[p.i]) {
		p.i++
	}
	return p.s[start:p.i]
}

// parseChallengeField parses one field value: #challenge.
func parseChallengeField(v string) ([]Challenge, bool) {
	p := &challengeScanner{s: v}
	var out []Challenge
	p.skipListSeparators()
	for !p.eof() {
		scheme := p.token()
		if scheme == "" {
			return nil, false
		}
		c := Challenge{Scheme: scheme, Params: map[string]string{}}
		sp := p.i
		p.skipOWS()
		if p.i > sp && !p.eof() && p.s[p.i] != ',' {
			if !p.challengeBody(&c) {
				return nil, false
			}
		}
		c.Realm = c.Params["realm"]
		c.Error = c.Params["error"]
		c.Scope = c.Params["scope"]
		c.ResourceMetadata = c.Params["resource_metadata"]
		out = append(out, c)
		if len(out) > maxChallenges {
			return nil, false
		}
		p.skipOWS()
		if p.eof() {
			break
		}
		if p.s[p.i] != ',' {
			return nil, false
		}
		p.skipListSeparators()
	}
	return out, true
}

// challengeBody parses what follows a scheme and its space: a token68, or a
// comma-separated list of auth-params that ends where the next challenge's
// scheme begins.
func (p *challengeScanner) challengeBody(c *Challenge) bool {
	// seen holds every param name of this challenge, kept or dropped, so a
	// dropped value still counts against the duplicate and param-count
	// bounds.
	seen := map[string]struct{}{}
	save := p.i
	if !p.authParam(c, seen) {
		// Not an auth-param: it must be a token68, alone up to the next comma.
		p.i = save
		clear(c.Params)
		return p.token68()
	}
	for {
		p.skipOWS()
		if p.eof() || p.s[p.i] != ',' {
			return true
		}
		// After a comma: another auth-param of this challenge (token BWS "=")
		// or the next challenge's scheme. Look ahead without consuming.
		save := p.i
		p.skipListSeparators()
		if p.eof() {
			return true
		}
		look := p.i
		if p.token() == "" {
			return false
		}
		p.skipOWS()
		isParam := !p.eof() && p.s[p.i] == '='
		if !isParam {
			p.i = save
			return true
		}
		p.i = look
		if !p.authParam(c, seen) {
			return false
		}
	}
}

// authParam parses token BWS "=" BWS ( token / quoted-string ). seen holds
// the names already parsed in this challenge.
func (p *challengeScanner) authParam(c *Challenge, seen map[string]struct{}) bool {
	name := p.token()
	if name == "" {
		return false
	}
	p.skipOWS()
	if p.eof() || p.s[p.i] != '=' {
		return false
	}
	p.i++
	p.skipOWS()
	var value string
	if !p.eof() && p.s[p.i] == '"' {
		v, ok := p.quotedString()
		if !ok {
			return false
		}
		value = v
	} else {
		value = p.token()
		if value == "" {
			return false
		}
	}
	if len(value) > maxChallengeValueBytes {
		return false
	}
	key := strings.ToLower(name)
	if _, dup := seen[key]; dup {
		return false
	}
	if len(seen) >= maxChallengeParams {
		return false
	}
	seen[key] = struct{}{}
	// A value is kept exactly as the server sent it, or not at all. One that
	// is not clean text is dropped, never cleaned: cleaning would hand
	// consumers text the server did not send (removing a soft hyphen from the
	// middle of a non-code can make it invalid_token; removing a tab between
	// "read" and "write" merges two scope tokens into a third), and the
	// credential helper protocol's rule that a value is dropped, never
	// altered, is built on these values.
	if cleanChallengeValue(value) {
		c.Params[key] = value
	}
	return true
}

// token68 parses 1*( ALPHA / DIGIT / "-" / "." / "_" / "~" / "+" / "/" ) *"="
// and requires that nothing but OWS follows it before a comma or the end. Its
// value is not kept: nothing reads it, and some schemes put a secret there.
func (p *challengeScanner) token68() bool {
	start := p.i
	for p.i < len(p.s) && isToken68Char(p.s[p.i]) {
		p.i++
	}
	if p.i == start {
		return false
	}
	for p.i < len(p.s) && p.s[p.i] == '=' {
		p.i++
	}
	if p.i-start > maxChallengeValueBytes {
		return false
	}
	p.skipOWS()
	return p.eof() || p.s[p.i] == ','
}

// quotedString parses DQUOTE *( qdtext / quoted-pair ) DQUOTE and returns the
// unescaped value.
func (p *challengeScanner) quotedString() (string, bool) {
	p.i++ // the opening quote
	var b strings.Builder
	for p.i < len(p.s) {
		ch := p.s[p.i]
		switch {
		case ch == '"':
			p.i++
			return b.String(), true
		case ch == '\\':
			if p.i+1 >= len(p.s) {
				return "", false
			}
			next := p.s[p.i+1]
			if next != '\t' && (next < 0x20 || next == 0x7f) {
				return "", false
			}
			b.WriteByte(next)
			p.i += 2
		case ch == '\t' || ch == ' ' || ch == 0x21 || (ch >= 0x23 && ch <= 0x5b) || (ch >= 0x5d && ch <= 0x7e) || ch >= 0x80:
			b.WriteByte(ch)
			p.i++
		default:
			return "", false
		}
		if b.Len() > maxChallengeValueBytes {
			return "", false
		}
	}
	return "", false
}

// cleanChallengeValue reports whether a server-controlled value is safe to
// hold and render as it is: valid UTF-8 with no control runes, no format runes
// (bidi overrides, zero-width characters, the soft hyphen) and no line or
// paragraph separators.
func cleanChallengeValue(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if isControlRune(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// isTchar is RFC 9110 §5.6.2 tchar.
func isTchar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

func isToken68Char(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("-._~+/", c) >= 0
}

// UnauthenticatedHint is the next step a final 401 suggests when the
// credential comes from bd's default ladder (the provider returns it from
// UnauthenticatedHint()). It names only configuration, never a value.
const UnauthenticatedHint = "run `bd auth status --check` to see which credential bd sends (BEADS_HTTP_TOKEN, BEADS_HTTP_TOKEN_COMMAND or the server's [host:port] section in the credentials file) and whether the server accepts it"

// maxChallengeEcho bounds each server value echoed into an error.
const maxChallengeEcho = 128

// challengeEcho renders the parts of a challenge worth showing an operator:
// the server's error code and realm, control runes stripped, bounded and
// quoted. Everything else (error_description, scope, metadata URLs) stays out
// of error text.
func challengeEcho(c *Challenge) string {
	if c == nil {
		return ""
	}
	var parts []string
	if c.Error != "" {
		parts = append(parts, "error="+echoValue(c.Error))
	}
	if c.Realm != "" {
		parts = append(parts, "realm="+echoValue(c.Realm))
	}
	return strings.Join(parts, " ")
}

func echoValue(s string) string {
	s = stripControlRunes(s)
	if len(s) > maxChallengeEcho {
		s = strings.ToValidUTF8(s[:maxChallengeEcho], "") + "..."
	}
	return strconv.Quote(s)
}

// originOf is scheme://host of a (redacted) server URL, or the URL itself
// when it does not parse.
func originOf(serverURL string) string {
	u, err := url.Parse(serverURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return serverURL
	}
	return u.Scheme + "://" + u.Host
}
