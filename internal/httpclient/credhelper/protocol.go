// Package credhelper runs a beads.credential/v1 credential helper: a
// separate program, selected by a credentials-file section with
// `method = helper`, that hands bd an access token for one server.
//
// The normative contract is engdocs/design/credential-helper-v1.md and the
// conformance fixtures in internal/creds/testdata/credhelper/. This package
// is the bd side of it: the request, the environment scrub, the run limits,
// the response reader, version negotiation and the in-process cache with
// refresh de-duplication.
//
// Nothing here ever puts an access token in an error, a status or a log line.
package credhelper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// APIVersion is the protocol version this bd speaks best.
const APIVersion = "beads.credential/v1"

// speaks lists, newest first, every version this bd speaks. A variable so a
// test can prove the negotiation path with a version no helper knows.
var speaks = []string{APIVersion}

// Protocol limits (the spec's Limits table).
const (
	maxRequestBytes      = 8 * 1024
	maxStdoutBytes       = 64 * 1024
	maxStderrKept        = 4 * 1024
	maxChallengeValue    = 256
	maxChallengeSum      = 1024
	maxExpiresIn         = 31536000
	maxDisplayRunes      = 256
	defaultTokenLifetime = 60 * time.Second
	expirySkew           = 10 * time.Second
)

// Actions.
const (
	ActionGet    = "get"
	ActionLogin  = "login"
	ActionLogout = "logout"
)

// Response kinds.
const (
	kindRequest    = "CredentialRequest"
	kindCredential = "Credential"
	kindStatus     = "Status"
	kindError      = "CredentialError"
)

// Error codes a helper may answer with.
const (
	CodeInteractionRequired    = "interaction_required"
	CodeAccessDenied           = "access_denied"
	CodeInvalidRequest         = "invalid_request"
	CodeTemporarilyUnavailable = "temporarily_unavailable"
	CodeUnsupportedVersion     = "unsupported_version"
	CodeUnsupportedAction      = "unsupported_action"
)

var errorCodes = map[string]bool{
	CodeInteractionRequired:    true,
	CodeAccessDenied:           true,
	CodeInvalidRequest:         true,
	CodeTemporarilyUnavailable: true,
	CodeUnsupportedVersion:     true,
	CodeUnsupportedAction:      true,
}

// The patterns compile on first use, not at package init: bd's startup
// allocation budget (TestServePackagesInitStaysUnderBudget) covers every
// package a command links.
var (
	timestampRE = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$`)
	})
	apiVersionRE = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^beads\.credential/v[1-9][0-9]*$`)
	})
)

// Member names the spec defines, per object.
var (
	envelopeNames = []string{"apiVersion", "kind"}
	kindNames     = map[string][]string{
		kindCredential: {"access_token", "token_type", "expirationTimestamp", "expires_in", "scope", "subject", "provider", "resource", "onboarding"},
		kindStatus:     {"subject", "expirationTimestamp", "provider", "resource", "onboarding"},
		kindError:      {"error", "error_description", "supported"},
	}
	reservedNames = []string{"token", "username"}
)

// Challenge is the request's challenge object: the filtered first Bearer
// challenge of the 401 that triggered a refresh. Untrusted server input.
type Challenge struct {
	Scheme           string `json:"scheme"`
	Realm            string `json:"realm,omitempty"`
	Error            string `json:"error,omitempty"`
	Scope            string `json:"scope,omitempty"`
	ResourceMetadata string `json:"resource_metadata,omitempty"`
}

// FilterChallenge applies the spec's challenge rules to the parsed first
// challenge of a 401: nil unless its scheme is Bearer; only the five named
// parameters; a value with a byte outside printable ASCII, or longer than
// 256 bytes, dropped (never truncated); then resource_metadata, scope and
// realm dropped in that order until the values sum to at most 1024 bytes.
func FilterChallenge(scheme, realm, errCode, scope, resourceMetadata string) *Challenge {
	if !strings.EqualFold(scheme, "Bearer") || !printableASCII(scheme) {
		return nil
	}
	keep := func(v string) string {
		if len(v) > maxChallengeValue || !printableASCII(v) {
			return ""
		}
		return v
	}
	c := &Challenge{
		Scheme:           scheme,
		Realm:            keep(realm),
		Error:            keep(errCode),
		Scope:            keep(scope),
		ResourceMetadata: keep(resourceMetadata),
	}
	sum := func() int {
		return len(c.Scheme) + len(c.Realm) + len(c.Error) + len(c.Scope) + len(c.ResourceMetadata)
	}
	for _, drop := range []*string{&c.ResourceMetadata, &c.Scope, &c.Realm} {
		if sum() <= maxChallengeSum {
			break
		}
		*drop = ""
	}
	return c
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// request is the CredentialRequest bd sends.
type request struct {
	APIVersion         string            `json:"apiVersion"`
	Kind               string            `json:"kind"`
	Action             string            `json:"action"`
	Resource           string            `json:"resource"`
	Origin             string            `json:"origin"`
	Interactive        bool              `json:"interactive"`
	Refresh            bool              `json:"refresh"`
	RefusedTokenSHA256 string            `json:"refused_token_sha256,omitempty"`
	Challenge          *Challenge        `json:"challenge,omitempty"`
	Config             map[string]string `json:"config,omitempty"`
	// Onboarding is the new-endpoint login extension: present only when bd
	// asks a trusted helper to onboard an endpoint, never in config (which is
	// the user's). The helper acknowledges it by echoing resource exactly.
	Onboarding *Onboarding `json:"onboarding,omitempty"`
	Client     client      `json:"client"`
}

// Onboarding is what bd tells a helper onboarding a new endpoint: the account
// handle bd derived for this configuration and resource. Every success reply
// to such a request acknowledges it by echoing the request's resource and
// this account (acknowledged).
type Onboarding struct {
	Account string `json:"account"`
}

type client struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ClientVersion is the client.version bd reports. Set by the caller (cmd/bd)
// for display; the default keeps a request valid in tests.
var ClientVersion = "dev"

// encodeRequest renders the request; it refuses one over 8 KiB.
func encodeRequest(r request, where string) ([]byte, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("%s: encode the helper request: %w", where, err)
	}
	if len(b) > maxRequestBytes {
		return nil, fmt.Errorf("%s: the helper request would be %d bytes, over the %d-byte limit; shorten or remove helper.<key> entries", where, len(b), maxRequestBytes)
	}
	return b, nil
}

// response is a helper's answer after it passed the reader rules.
type response struct {
	resource   string
	onboarding string // the account a reply echoes in its onboarding member
	provider   ProviderInfo
	kind       string
	// Credential
	token   string
	expiry  time.Time // zero: none given
	subject string    // sanitized
	scope   string
	// CredentialError
	code        string
	description string // sanitized
	supported   []string
}

type wireResponse struct {
	Resource            json.RawMessage `json:"resource"`
	Onboarding          json.RawMessage `json:"onboarding"`
	Provider            json.RawMessage `json:"provider"`
	APIVersion          string          `json:"apiVersion"`
	Kind                string          `json:"kind"`
	AccessToken         string          `json:"access_token"` //nolint:gosec // G117: protocol field name, not a secret
	TokenType           string          `json:"token_type"`
	ExpirationTimestamp string          `json:"expirationTimestamp"`
	ExpiresIn           *int64          `json:"expires_in"`
	Scope               string          `json:"scope"`
	Subject             string          `json:"subject"`
	Error               string          `json:"error"`
	ErrorDescription    *string         `json:"error_description"`
	Supported           []string        `json:"supported"`
}

// errProtocol marks a response that breaks the reader rules.
var errProtocol = errors.New("protocol error")

func protoErr(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errProtocol}, args...)...)
}

// parseResponse applies the spec's reader rules to raw, the helper's stdout,
// for a request in version want. It never puts a member value in an error.
func parseResponse(raw []byte, want string, now time.Time) (response, error) {
	if bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) {
		return response{}, protoErr("the output starts with a byte-order mark")
	}
	if !utf8.Valid(raw) {
		return response{}, protoErr("the output is not UTF-8")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return response{}, protoErr("no output")
	}
	if trimmed[0] != '{' {
		return response{}, protoErr("the output is not a JSON object")
	}
	top, err := scanMembers(trimmed)
	if err != nil {
		return response{}, err
	}
	if err := checkCase(top, envelopeNames); err != nil {
		return response{}, err
	}
	var w wireResponse
	if err := json.Unmarshal(trimmed, &w); err != nil {
		// json's messages name the Go field type, never the value.
		return response{}, protoErr("the output does not decode (%s)", jsonErrorShape(err))
	}
	if w.APIVersion == "" {
		return response{}, protoErr("missing apiVersion")
	}
	if w.Kind == "" {
		return response{}, protoErr("missing kind")
	}
	defined, known := kindNames[w.Kind]
	if !known {
		return response{}, protoErr("unknown kind")
	}
	if err := checkCase(top, defined); err != nil {
		return response{}, err
	}
	for _, name := range top {
		for _, r := range reservedNames {
			if strings.EqualFold(name, r) {
				return response{}, protoErr("reserved member name %s", quoteName(name))
			}
		}
	}
	unsupportedVersion := w.Kind == kindError && w.Error == CodeUnsupportedVersion
	if unsupportedVersion {
		if !apiVersionRE().MatchString(w.APIVersion) {
			return response{}, protoErr("apiVersion is not a beads.credential version")
		}
	} else if w.APIVersion != want {
		return response{}, protoErr("apiVersion is not %q, the version asked", want)
	}
	switch w.Kind {
	case kindCredential:
		r, err := parseCredential(w, now)
		r.resource, r.onboarding = replyResource(w.Resource), replyOnboarding(w.Onboarding)
		return r, err
	case kindStatus:
		for _, name := range top {
			if strings.EqualFold(name, "access_token") {
				return response{}, protoErr("a Status never carries a token")
			}
		}
		exp, err := parseTimestamp(w.ExpirationTimestamp)
		if err != nil {
			return response{}, err
		}
		return response{kind: kindStatus, resource: replyResource(w.Resource), onboarding: replyOnboarding(w.Onboarding), provider: parseProvider(w.Provider, ""), subject: Sanitize(w.Subject), expiry: exp}, nil
	default: // kindError
		for _, name := range top {
			if strings.EqualFold(name, "access_token") {
				return response{}, protoErr("a CredentialError never carries a token")
			}
		}
		if w.Error == "" {
			return response{}, protoErr("a CredentialError without error")
		}
		if !errorCodes[w.Error] {
			return response{}, protoErr("unknown error code")
		}
		if unsupportedVersion {
			if !slices.Contains(w.Supported, w.APIVersion) {
				return response{}, protoErr("unsupported_version without supported response version")
			}
			for _, v := range w.Supported {
				if !apiVersionRE().MatchString(v) {
					return response{}, protoErr("a supported entry is not a beads.credential version")
				}
			}
		} else if slices.Contains(top, "supported") {
			return response{}, protoErr("supported is only sent with unsupported_version")
		}
		var description string
		if w.ErrorDescription != nil {
			description = Sanitize(*w.ErrorDescription)
		} else if slices.Contains(top, "error_description") {
			return response{}, protoErr("error_description must be a string")
		}
		return response{kind: kindError, code: w.Error, description: description, supported: w.Supported}, nil
	}
}

func parseCredential(w wireResponse, now time.Time) (response, error) {
	if w.AccessToken == "" {
		return response{}, protoErr("missing access_token")
	}
	for _, r := range w.AccessToken {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return response{}, protoErr("access_token contains whitespace or a control character")
		}
	}
	if w.TokenType != "" && !strings.EqualFold(w.TokenType, "Bearer") {
		return response{}, protoErr("token_type is not Bearer")
	}
	if w.ExpiresIn != nil && (*w.ExpiresIn < 1 || *w.ExpiresIn > maxExpiresIn) {
		return response{}, protoErr("expires_in must be an integer from 1 to %d", maxExpiresIn)
	}
	exp, err := parseTimestamp(w.ExpirationTimestamp)
	if err != nil {
		return response{}, err
	}
	if exp.IsZero() && w.ExpiresIn != nil {
		exp = now.Add(time.Duration(*w.ExpiresIn) * time.Second)
	}
	return response{kind: kindCredential, provider: parseProvider(w.Provider, w.AccessToken), token: w.AccessToken, expiry: exp, subject: safeSubject(w.Subject, w.AccessToken), scope: Sanitize(w.Scope)}, nil
}

func parseTimestamp(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	const msg = "expirationTimestamp is not RFC 3339 YYYY-MM-DDTHH:MM:SS[.frac](Z|±HH:MM)"
	if !timestampRE().MatchString(s) {
		return time.Time{}, protoErr(msg)
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, protoErr(msg)
	}
	return t, nil
}

// scanMembers checks framing over the whole value: exactly one JSON object
// and unique member names in every object. It returns the top-level names.
func scanMembers(raw []byte) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var top []string
	var walk func(depth int) error
	walk = func(depth int) error {
		if depth > 64 {
			return protoErr("the output nests too deeply")
		}
		tok, err := dec.Token()
		if err != nil {
			return protoErr("the output is not one JSON object")
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return protoErr("the output is not one JSON object")
				}
				key, _ := kt.(string)
				if seen[key] {
					return protoErr("duplicate member name %s", quoteName(key))
				}
				seen[key] = true
				if depth == 0 {
					top = append(top, key)
				}
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil {
				return protoErr("the output is not one JSON object")
			}
		case json.Delim('['):
			for dec.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil {
				return protoErr("the output is not one JSON object")
			}
		}
		return nil
	}
	if err := walk(0); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, protoErr("trailing data after the JSON object")
	}
	return top, nil
}

// checkCase refuses a member name that differs only in case from a defined one.
func checkCase(keys, defined []string) error {
	for _, key := range keys {
		for _, d := range defined {
			if key != d && strings.EqualFold(key, d) {
				return protoErr("member name %s differs only in case from %q", quoteName(key), d)
			}
		}
	}
	return nil
}

// quoteName renders a member name for an error: names are protocol
// vocabulary, but a helper chooses them, so they are bounded and escaped.
func quoteName(name string) string {
	if len(name) > 64 {
		name = strings.ToValidUTF8(name[:64], "") + "..."
	}
	return fmt.Sprintf("%q", name)
}

// jsonErrorShape names what failed to decode without any value: a type
// error names the member and the Go type; anything else is generic.
func jsonErrorShape(err error) string {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		// te.Value is "number 1.5" for a number: only its JSON kind is
		// shown, never the literal.
		kind, _, _ := strings.Cut(te.Value, " ")
		return fmt.Sprintf("member %s cannot unmarshal a JSON %s", quoteName(te.Field), kind)
	}
	return "malformed JSON"
}

// Sanitize prepares helper-supplied display text (subject, scope,
// error_description, stderr): control characters and Unicode format
// characters (Cf) removed, one line, at most 256 characters.
func Sanitize(s string) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	n := 0
	for _, r := range s {
		if isControlOrFormat(r) {
			continue
		}
		if n == maxDisplayRunes {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

func isControlOrFormat(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

// ProviderInfo is unverified display text. It is never a cache or account key.
type ProviderInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var providerID = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
})

func (p ProviderInfo) Safe() ProviderInfo {
	p.Name = strings.TrimSpace(Sanitize(p.Name))
	if !providerID().MatchString(p.ID) || p.Name == "" {
		return ProviderInfo{}
	}
	return p
}

func containsCredential(value, secret string) bool {
	if secret == "" {
		return false
	}
	clean := Sanitize(secret)
	return strings.Contains(value, secret) || clean != "" && strings.Contains(Sanitize(value), clean)
}

func safeSubject(subject, secret string) string {
	if containsCredential(subject, secret) {
		return ""
	}
	return Sanitize(subject)
}

func parseProvider(raw json.RawMessage, secret string) ProviderInfo {
	var p ProviderInfo
	if len(raw) == 0 || json.Unmarshal(raw, &p) != nil {
		return ProviderInfo{}
	}
	if containsCredential(p.Name, secret) || containsCredential(p.ID, secret) {
		return ProviderInfo{}
	}
	return p.Safe()
}

// replyResource is a success reply's top-level resource string, or "".
// Ordinary helpers may omit it; only the onboarding extension reads it. A
// case variant of the name is refused with the reply (checkCase).
func replyResource(raw json.RawMessage) string {
	var resource string
	if json.Unmarshal(raw, &resource) != nil {
		return ""
	}
	return resource
}

// replyOnboarding is the account a success reply echoes in its top-level
// onboarding object, or "": the extension's acknowledgement, which a helper
// that does not know the extension never sends. The account member must be
// spelled exactly.
func replyOnboarding(raw json.RawMessage) string {
	var members map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &members) != nil {
		return ""
	}
	for name := range members {
		if name != "account" && strings.EqualFold(name, "account") {
			return ""
		}
	}
	var account string
	if json.Unmarshal(members["account"], &account) != nil {
		return ""
	}
	return account
}
