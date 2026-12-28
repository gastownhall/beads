package creds

// Conformance fixtures for the credential helper protocol beads.credential/v1
// (engdocs/design/credential-helper-v1.md). The protocol is not implemented
// yet; these tests pin the fixtures to the spec, and pin the promise that a v1
// Credential is also a valid BEADS_HTTP_TOKEN_COMMAND output for the legacy
// parser in command.go.
//
// validateCredhelperFixture applies the reader rules the spec gives bd:
// framing (UTF-8, no BOM, one object, unique member names), exact-case member
// names, reserved names, the envelope and the per-kind rules. Like bd, it
// ignores unknown response members. Requests are what bd emits, so they are
// decoded strictly. The valid-fixture test additionally decodes every valid
// fixture strictly into the mirror types, to catch typos in the fixtures.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	credhelperAPIVersion        = "beads.credential/v1"
	credhelperChallengeValueMax = 256
	credhelperChallengeSumMax   = 1024
	credhelperRequestMax        = 8 * 1024
	credhelperExpiresInMax      = 31536000 // one year
	credhelperFixtureDir        = "testdata/credhelper"
)

var (
	credhelperTimestampRE  = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$`)
	credhelperSHA256RE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	credhelperAPIVersionRE = regexp.MustCompile(`^beads\.credential/v[1-9][0-9]*$`)
)

// Member names the spec defines, per object. A member that matches a name
// defined for its own object only case-insensitively is refused; a name
// defined only for another object or kind is unknown and ignored.
var (
	credhelperEnvelopeNames = []string{"apiVersion", "kind"}
	credhelperKindNames     = map[string][]string{
		"CredentialRequest": {"action", "resource", "origin", "interactive", "refresh", "refused_token_sha256", "challenge", "config", "onboarding", "client"},
		"Credential":        {"access_token", "token_type", "expirationTimestamp", "expires_in", "scope", "subject", "provider", "resource", "onboarding"},
		"Status":            {"subject", "expirationTimestamp", "provider", "resource", "onboarding"},
		"CredentialError":   {"error", "error_description", "supported"},
	}
	credhelperChallengeNames = []string{"scheme", "realm", "error", "scope", "resource_metadata"}
	credhelperClientNames    = []string{"name", "version"}
)

// checkCredhelperCase refuses a key of obj that differs only in case from one
// of defined.
func checkCredhelperCase(keys []string, defined []string) error {
	for _, key := range keys {
		for _, d := range defined {
			if key != d && strings.EqualFold(key, d) {
				return fmt.Errorf("member name %q differs only in case from %q", key, d)
			}
		}
	}
	return nil
}

func credhelperObjectKeys(raw json.RawMessage) []string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// credhelperReservedNames may not appear in any response, in any letter case:
// the legacy parser reads them (token before access_token; username as a
// credential username).
var credhelperReservedNames = []string{"token", "username"}

type credhelperHeader struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
}

type credhelperChallenge struct {
	Scheme           string `json:"scheme,omitempty"`
	Realm            string `json:"realm,omitempty"`
	Error            string `json:"error,omitempty"`
	Scope            string `json:"scope,omitempty"`
	ResourceMetadata string `json:"resource_metadata,omitempty"`
}

type credhelperClient struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type credhelperRequest struct {
	APIVersion         string                `json:"apiVersion"`
	Kind               string                `json:"kind"`
	Action             string                `json:"action"`
	Resource           string                `json:"resource"`
	Origin             string                `json:"origin"`
	Interactive        *bool                 `json:"interactive"`
	Refresh            *bool                 `json:"refresh"`
	RefusedTokenSHA256 string                `json:"refused_token_sha256,omitempty"`
	Challenge          *credhelperChallenge  `json:"challenge,omitempty"`
	Config             map[string]string     `json:"config,omitempty"`
	Onboarding         *credhelperOnboarding `json:"onboarding,omitempty"`
	Client             *credhelperClient     `json:"client"`
}

// credhelperOnboarding mirrors the new-endpoint login extension: bd's own
// account handle, never a config key.
type credhelperOnboarding struct {
	Account string `json:"account"`
}

type credhelperProvider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type credhelperCredential struct {
	Resource            string                `json:"resource,omitempty"`
	Onboarding          *credhelperOnboarding `json:"onboarding,omitempty"`
	Provider            *credhelperProvider   `json:"provider,omitempty"`
	APIVersion          string                `json:"apiVersion"`
	Kind                string                `json:"kind"`
	AccessToken         string                `json:"access_token"` //nolint:gosec // G117: protocol field name (wire format), not an embedded secret
	TokenType           string                `json:"token_type,omitempty"`
	ExpirationTimestamp string                `json:"expirationTimestamp,omitempty"`
	ExpiresIn           *int64                `json:"expires_in,omitempty"`
	Scope               string                `json:"scope,omitempty"`
	Subject             string                `json:"subject,omitempty"`
}

type credhelperStatus struct {
	Resource            string                `json:"resource,omitempty"`
	Onboarding          *credhelperOnboarding `json:"onboarding,omitempty"`
	Provider            *credhelperProvider   `json:"provider,omitempty"`
	APIVersion          string                `json:"apiVersion"`
	Kind                string                `json:"kind"`
	Subject             string                `json:"subject,omitempty"`
	ExpirationTimestamp string                `json:"expirationTimestamp,omitempty"`
}

type credhelperError struct {
	APIVersion       string   `json:"apiVersion"`
	Kind             string   `json:"kind"`
	Error            string   `json:"error"`
	ErrorDescription string   `json:"error_description,omitempty"`
	Supported        []string `json:"supported,omitempty"`
}

var credhelperErrorCodes = map[string]bool{
	"interaction_required":    true,
	"access_denied":           true,
	"invalid_request":         true,
	"temporarily_unavailable": true,
	"unsupported_version":     true,
	"unsupported_action":      true,
}

// credhelperFixture is one fixture after it passed the spec's rules.
type credhelperFixture struct {
	kind       string
	action     string                // CredentialRequest only
	errorCode  string                // CredentialError only
	credential *credhelperCredential // Credential only
	expiry     time.Time             // Credential with expirationTimestamp only
}

// decodeStrict decodes exactly one JSON value into v, refusing unknown fields
// and any trailing output.
func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after the JSON object")
	}
	return nil
}

// scanCredhelperMembers checks framing over the whole value: exactly one JSON
// object and unique member names in every object. It returns the top-level
// member names.
func scanCredhelperMembers(raw []byte) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var top []string
	var walk func(depth int) error
	walk = func(depth int) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return err
				}
				key, _ := kt.(string)
				if seen[key] {
					return fmt.Errorf("duplicate member name %q", key)
				}
				seen[key] = true
				if depth == 0 {
					top = append(top, key)
				}
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		case json.Delim('['):
			for dec.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		}
		return nil
	}
	if err := walk(0); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the JSON object")
	}
	return top, nil
}

func validateCredhelperFixture(raw []byte) (credhelperFixture, error) {
	if bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) {
		return credhelperFixture{}, errors.New("output starts with a byte-order mark")
	}
	if !utf8.Valid(raw) {
		return credhelperFixture{}, errors.New("output is not UTF-8")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return credhelperFixture{}, errors.New("not a JSON object")
	}
	top, err := scanCredhelperMembers(trimmed)
	if err != nil {
		return credhelperFixture{}, err
	}
	if err := checkCredhelperCase(top, credhelperEnvelopeNames); err != nil {
		return credhelperFixture{}, err
	}
	var h credhelperHeader
	if err := json.Unmarshal(trimmed, &h); err != nil {
		return credhelperFixture{}, fmt.Errorf("header: %w", err)
	}
	if h.APIVersion == "" {
		return credhelperFixture{}, errors.New("missing apiVersion")
	}
	if h.Kind == "" {
		return credhelperFixture{}, errors.New("missing kind")
	}
	if err := checkCredhelperCase(top, credhelperKindNames[h.Kind]); err != nil {
		return credhelperFixture{}, err
	}
	if h.Kind == "CredentialRequest" {
		var objs map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &objs); err != nil {
			return credhelperFixture{}, err
		}
		if err := checkCredhelperCase(credhelperObjectKeys(objs["challenge"]), credhelperChallengeNames); err != nil {
			return credhelperFixture{}, err
		}
		if err := checkCredhelperCase(credhelperObjectKeys(objs["client"]), credhelperClientNames); err != nil {
			return credhelperFixture{}, err
		}
	}
	if h.Kind != "CredentialRequest" {
		for _, name := range top {
			for _, r := range credhelperReservedNames {
				if strings.EqualFold(name, r) {
					return credhelperFixture{}, fmt.Errorf("reserved member name %q", name)
				}
			}
		}
	}
	// Only an unsupported_version error may name a version other than the
	// request's; every other response echoes it.
	versionOK := h.APIVersion == credhelperAPIVersion
	if h.Kind == "CredentialError" {
		var e credhelperError
		if json.Unmarshal(trimmed, &e) == nil && e.Error == "unsupported_version" {
			versionOK = credhelperAPIVersionRE.MatchString(h.APIVersion)
		}
	}
	if !versionOK {
		return credhelperFixture{}, fmt.Errorf("apiVersion %q is not %q", h.APIVersion, credhelperAPIVersion)
	}
	switch h.Kind {
	case "CredentialRequest":
		var r credhelperRequest
		if err := decodeStrict(trimmed, &r); err != nil {
			return credhelperFixture{}, err
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err != nil {
			return credhelperFixture{}, err
		}
		if compact.Len() > credhelperRequestMax {
			return credhelperFixture{}, fmt.Errorf("request over %d bytes encoded", credhelperRequestMax)
		}
		return credhelperFixture{kind: h.Kind, action: r.Action}, validateCredhelperRequest(r)
	case "Credential":
		var c credhelperCredential
		if err := json.Unmarshal(trimmed, &c); err != nil {
			return credhelperFixture{}, err
		}
		exp, err := validateCredhelperCredential(c)
		return credhelperFixture{kind: h.Kind, credential: &c, expiry: exp}, err
	case "Status":
		for _, name := range top {
			if strings.EqualFold(name, "access_token") {
				return credhelperFixture{}, errors.New("a Status never carries a token")
			}
		}
		var s credhelperStatus
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return credhelperFixture{}, err
		}
		if _, err := parseCredhelperTimestamp(s.ExpirationTimestamp); err != nil {
			return credhelperFixture{}, err
		}
		return credhelperFixture{kind: h.Kind}, nil
	case "CredentialError":
		for _, name := range top {
			if strings.EqualFold(name, "access_token") {
				return credhelperFixture{}, errors.New("a CredentialError never carries a token")
			}
		}
		// Presence, not value: a null supported or error_description is
		// still the member.
		var members map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &members); err != nil {
			return credhelperFixture{}, err
		}
		if raw, ok := members["error_description"]; ok && !bytes.HasPrefix(bytes.TrimSpace(raw), []byte(`"`)) {
			return credhelperFixture{}, errors.New("error_description must be a string")
		}
		var e credhelperError
		if err := json.Unmarshal(trimmed, &e); err != nil {
			return credhelperFixture{}, err
		}
		_, supported := members["supported"]
		return credhelperFixture{kind: h.Kind, errorCode: e.Error}, validateCredhelperError(e, supported)
	default:
		return credhelperFixture{}, fmt.Errorf("unknown kind %q", h.Kind)
	}
}

func validateCredhelperRequest(r credhelperRequest) error {
	switch r.Action {
	case "":
		return errors.New("missing action")
	case "get", "login", "logout":
	default:
		return fmt.Errorf("unknown action %q", r.Action)
	}
	if r.Interactive == nil {
		return errors.New("missing interactive")
	}
	if *r.Interactive != (r.Action == "login") {
		return errors.New("interactive must be true exactly for login")
	}
	if r.Refresh == nil {
		return errors.New("missing refresh")
	}
	if *r.Refresh && r.Action != "get" {
		return errors.New("refresh is only valid on get")
	}
	if *r.Refresh != (r.RefusedTokenSHA256 != "") {
		return errors.New("refused_token_sha256 is sent exactly with refresh")
	}
	if r.RefusedTokenSHA256 != "" && !credhelperSHA256RE.MatchString(r.RefusedTokenSHA256) {
		return errors.New("refused_token_sha256 is not lowercase hex SHA-256")
	}
	if r.Client == nil || r.Client.Name == "" || r.Client.Version == "" {
		return errors.New("missing client name or version")
	}
	if err := validateCredhelperOrigin(r.Origin); err != nil {
		return err
	}
	if err := validateCredhelperResource(r.Resource, r.Origin); err != nil {
		return err
	}
	if r.Onboarding != nil && !credhelperOnboardingAccountRE.MatchString(r.Onboarding.Account) {
		return errors.New(`onboarding account must be "bd-" and 64 lowercase hex digits`)
	}
	if r.Challenge != nil {
		if !*r.Refresh {
			return errors.New("challenge is only sent with refresh")
		}
		return validateCredhelperChallenge(*r.Challenge)
	}
	return nil
}

// credhelperOnboardingAccountRE is the account bd derives for new-endpoint
// login: "bd-" and the SHA-256 of the configuration id, NUL and the resource.
var credhelperOnboardingAccountRE = regexp.MustCompile(`^bd-[0-9a-f]{64}$`)

func validateCredhelperOrigin(origin string) error {
	if origin == "" {
		return errors.New("missing origin")
	}
	u, err := url.Parse(origin)
	if err != nil {
		return fmt.Errorf("origin does not parse: %w", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("origin scheme must be https or http")
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(origin, "?#") {
		return errors.New("origin must be scheme://host:port only")
	}
	if u.Port() == "" {
		return errors.New("origin must spell out the port")
	}
	if origin != strings.ToLower(origin) {
		return errors.New("origin must be lowercase")
	}
	return nil
}

func validateCredhelperResource(resource, origin string) error {
	if resource == "" {
		return errors.New("missing resource")
	}
	u, err := url.Parse(resource)
	if err != nil {
		return fmt.Errorf("resource does not parse: %w", err)
	}
	if !u.IsAbs() || u.Host == "" {
		return errors.New("resource must be an absolute URL")
	}
	if u.User != nil {
		return errors.New("resource must not carry userinfo")
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(resource, "?") {
		return errors.New("resource must not carry a query")
	}
	if u.Fragment != "" || strings.Contains(resource, "#") {
		return errors.New("resource must not carry a fragment")
	}
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if strings.ToLower(u.Scheme)+"://"+host+":"+port != origin {
		return errors.New("resource is not on the request's origin")
	}
	return nil
}

func validateCredhelperChallenge(c credhelperChallenge) error {
	if c.Scheme == "" {
		return errors.New("challenge without scheme")
	}
	sum := 0
	for _, v := range []string{c.Scheme, c.Realm, c.Error, c.Scope, c.ResourceMetadata} {
		if len(v) > credhelperChallengeValueMax {
			return fmt.Errorf("challenge value over %d bytes", credhelperChallengeValueMax)
		}
		for i := 0; i < len(v); i++ {
			if v[i] < 0x20 || v[i] > 0x7e {
				return errors.New("challenge value outside printable ASCII")
			}
		}
		sum += len(v)
	}
	if sum > credhelperChallengeSumMax {
		return fmt.Errorf("challenge values sum to over %d bytes", credhelperChallengeSumMax)
	}
	return nil
}

func validateCredhelperCredential(c credhelperCredential) (time.Time, error) {
	if c.AccessToken == "" {
		return time.Time{}, errors.New("missing access_token")
	}
	for _, r := range c.AccessToken {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return time.Time{}, errors.New("access_token contains whitespace or a control character")
		}
	}
	if c.TokenType != "" && !strings.EqualFold(c.TokenType, "Bearer") {
		return time.Time{}, errors.New("token_type is not Bearer")
	}
	if c.ExpiresIn != nil && (*c.ExpiresIn < 1 || *c.ExpiresIn > credhelperExpiresInMax) {
		return time.Time{}, fmt.Errorf("expires_in must be an integer from 1 to %d", credhelperExpiresInMax)
	}
	return parseCredhelperTimestamp(c.ExpirationTimestamp)
}

func parseCredhelperTimestamp(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	const msg = "expirationTimestamp is not RFC 3339 YYYY-MM-DDTHH:MM:SS[.frac](Z|±HH:MM)"
	if !credhelperTimestampRE.MatchString(s) {
		return time.Time{}, errors.New(msg)
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, errors.New(msg)
	}
	return t, nil
}

// validateCredhelperError applies the CredentialError rules; supported says
// whether the member is present at all, null included.
func validateCredhelperError(e credhelperError, supported bool) error {
	if e.Error == "" {
		return errors.New("missing error")
	}
	if !credhelperErrorCodes[e.Error] {
		return fmt.Errorf("unknown error code %q", e.Error)
	}
	if e.Error == "unsupported_version" {
		if len(e.Supported) == 0 {
			return errors.New("unsupported_version without supported")
		}
		for _, v := range e.Supported {
			if !credhelperAPIVersionRE.MatchString(v) {
				return errors.New("supported entry is not a beads.credential version")
			}
		}
		if !slices.Contains(e.Supported, e.APIVersion) {
			return errors.New("supported does not list the reply's own apiVersion")
		}
	} else if supported {
		return errors.New("supported is only sent with unsupported_version")
	}
	return nil
}

func readCredhelperFixtures(t *testing.T, sub string) map[string][]byte {
	t.Helper()
	dir := filepath.Join(credhelperFixtureDir, sub)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	out := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		out[e.Name()] = raw
	}
	if len(out) == 0 {
		t.Fatalf("no fixtures in %s", dir)
	}
	return out
}

func kindFilePrefix(kind string) string {
	switch kind {
	case "CredentialRequest":
		return "request-"
	case "Credential":
		return "credential-"
	case "Status":
		return "status-"
	case "CredentialError":
		return "error-"
	}
	return "?"
}

// Authored examples are stricter than production, which ignores unusable
// display metadata and only requires the acknowledgement (the resource and
// the onboarding account echoed exactly) for new-login helpers. It reports
// whether raw carries provider metadata with a resource echo, and whether it
// carries a whole onboarding acknowledgement.
func checkSuccessFixture(raw []byte) (complete, acknowledges bool, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return false, false, err
	}
	if err := checkCredhelperCase(credhelperObjectKeys(raw), []string{"provider", "resource", "onboarding"}); err != nil {
		return false, false, err
	}
	if value, ok := fields["resource"]; ok {
		var resource string
		if err := json.Unmarshal(value, &resource); err != nil {
			return false, false, err
		}
		u, err := url.Parse(resource)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || strings.ContainsAny(resource, "?#") {
			return false, false, errors.New("invalid resource echo")
		}
	}
	if value, ok := fields["onboarding"]; ok {
		var onboarding credhelperOnboarding
		if err := decodeStrict(value, &onboarding); err != nil {
			return false, false, err
		}
		if err := checkCredhelperCase(credhelperObjectKeys(value), []string{"account"}); err != nil {
			return false, false, err
		}
		if !credhelperOnboardingAccountRE.MatchString(onboarding.Account) {
			return false, false, errors.New(`onboarding account must be "bd-" and 64 lowercase hex digits`)
		}
		if fields["resource"] == nil {
			return false, false, errors.New("an onboarding acknowledgement also echoes resource")
		}
		acknowledges = true
	}
	value, ok := fields["provider"]
	if !ok {
		return false, acknowledges, nil
	}
	var provider credhelperProvider
	if err := decodeStrict(value, &provider); err != nil {
		return false, false, err
	}
	if err := checkCredhelperCase(credhelperObjectKeys(value), []string{"id", "name"}); err != nil {
		return false, false, err
	}
	if !credhelperProviderID.MatchString(provider.ID) || strings.TrimSpace(provider.Name) == "" || strings.IndexFunc(provider.Name, unicode.IsControl) >= 0 {
		return false, false, errors.New("invalid provider metadata")
	}
	return fields["resource"] != nil, acknowledges, nil
}

var credhelperProviderID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func TestCredhelperSuccessFixtureMetadata(t *testing.T) {
	account := "bd-" + strings.Repeat("0", 64)
	for _, bad := range []string{`{"provider":null}`, `{"provider":{"name":"Label"}}`, `{"provider":{"id":"abc"}}`, `{"provider":{"id":"bad id","name":"Label"}}`, `{"provider":{"id":"abc","name":"  "}}`, `{"provider":{"ID":"abc","name":"Label"}}`, `{"provider":{"id":"abc","name":"Label","extra":1}}`, `{"resource":null}`, `{"resource":"relative"}`,
		`{"onboarding":null,"resource":"https://h/"}`, `{"onboarding":{"account":"bd-short"},"resource":"https://h/"}`, `{"onboarding":{"Account":"` + account + `"},"resource":"https://h/"}`, `{"onboarding":{"account":"` + account + `"}}`, `{"Onboarding":{"account":"` + account + `"},"resource":"https://h/"}`} {
		if _, _, err := checkSuccessFixture([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestCredhelperValidFixturesConform(t *testing.T) {
	seen := map[string]bool{}
	for name, raw := range readCredhelperFixtures(t, "valid") {
		t.Run(name, func(t *testing.T) {
			f, err := validateCredhelperFixture(raw)
			if err != nil {
				t.Fatalf("valid fixture refused: %v", err)
			}
			if !strings.HasPrefix(name, kindFilePrefix(f.kind)) {
				t.Fatalf("fixture of kind %s should be named %s*.json", f.kind, kindFilePrefix(f.kind))
			}
			// Strict decode: catches a typo that the reader would ignore.
			var target any
			switch f.kind {
			case "CredentialRequest":
				target = &credhelperRequest{}
			case "Credential":
				target = &credhelperCredential{}
			case "Status":
				target = &credhelperStatus{}
			case "CredentialError":
				target = &credhelperError{}
			}
			if err := decodeStrict(bytes.TrimSpace(raw), target); err != nil {
				t.Fatalf("valid fixture has a member the spec does not define: %v", err)
			}
			if f.kind == "Credential" || f.kind == "Status" {
				complete, acknowledges, err := checkSuccessFixture(raw)
				if err != nil {
					t.Fatal(err)
				}
				if complete {
					seen[f.kind+"/provider+resource"] = true
				}
				if acknowledges {
					seen[f.kind+"/onboarding"] = true
				}
			}
			seen[f.kind] = true
			if f.action != "" {
				seen[f.kind+"/"+f.action] = true
			}
			if f.errorCode != "" {
				seen["CredentialError/"+f.errorCode] = true
			}
		})
	}
	want := []string{
		"CredentialRequest/get", "CredentialRequest/login", "CredentialRequest/logout",
		"Credential", "Status", "CredentialError", "Credential/provider+resource", "Status/provider+resource",
		"Credential/onboarding", "Status/onboarding",
	}
	for code := range credhelperErrorCodes {
		want = append(want, "CredentialError/"+code)
	}
	for _, w := range want {
		if !seen[w] {
			t.Errorf("no valid fixture covers %s", w)
		}
	}
}

// credhelperInvalid lists every fixture in testdata/credhelper/invalid with a
// substring of the reason it must be refused for.
var credhelperInvalid = map[string]string{
	"array.json":                                    "not a JSON object",
	"not-json.json":                                 "not a JSON object",
	"trailing-data.json":                            "trailing data",
	"credential-bom.json":                           "byte-order mark",
	"credential-not-utf8.json":                      "not UTF-8",
	"credential-duplicate-member.json":              "duplicate member name",
	"credential-case-variant-field.json":            "differs only in case",
	"credential-case-variant-access-token.json":     "differs only in case",
	"credential-case-variant-resource.json":         "differs only in case",
	"credential-case-variant-provider.json":         "differs only in case",
	"status-case-variant-onboarding.json":           "differs only in case",
	"credential-legacy-token-field.json":            `reserved member name "token"`,
	"credential-token-case-variant.json":            `reserved member name "Token"`,
	"credential-username-field.json":                `reserved member name "username"`,
	"credential-username-upper.json":                `reserved member name "USERNAME"`,
	"credential-missing-access-token.json":          "missing access_token",
	"credential-empty-access-token.json":            "missing access_token",
	"credential-whitespace-access-token.json":       "whitespace",
	"credential-dpop-token-type.json":               "not Bearer",
	"credential-mac-token-type.json":                "not Bearer",
	"credential-bad-expiration.json":                "RFC 3339",
	"credential-expiration-no-zone.json":            "RFC 3339",
	"credential-expiration-lowercase.json":          "RFC 3339",
	"credential-expiration-no-seconds.json":         "RFC 3339",
	"credential-expiration-comma-fraction.json":     "RFC 3339",
	"credential-expiration-ten-digit-fraction.json": "RFC 3339",
	"status-access-token-case-variant.json":         "a Status never carries a token",
	"request-challenge-case-variant.json":           "differs only in case",
	"credential-zero-expires-in.json":               "expires_in must be",
	"credential-expires-in-too-large.json":          "expires_in must be",
	"credential-string-expires-in.json":             "cannot unmarshal",
	"credential-missing-apiversion.json":            "missing apiVersion",
	"credential-wrong-apiversion.json":              "apiVersion",
	"credential-missing-kind.json":                  "missing kind",
	"credential-unknown-kind.json":                  "unknown kind",
	"status-with-access-token.json":                 "a Status never carries a token",
	"status-with-token-upper.json":                  `reserved member name "TOKEN"`,
	"status-with-username.json":                     `reserved member name "username"`,
	"status-bad-expiration.json":                    "RFC 3339",
	"error-missing-code.json":                       "missing error",
	"error-unknown-code.json":                       "unknown error code",
	"error-unsupported-version-no-supported.json":   "without supported",
	"error-supported-on-other-code.json":            "only sent with unsupported_version",
	"error-other-apiversion.json":                   "apiVersion",
	"error-with-access-token.json":                  "a CredentialError never carries a token",
	"error-unsupported-version-lacks-own.json":      "does not list the reply's own apiVersion",
	"error-supported-null-on-other-code.json":       "only sent with unsupported_version",
	"error-description-not-string.json":             "error_description must be a string",
	"error-description-null.json":                   "error_description must be a string",
	"request-missing-action.json":                   "missing action",
	"request-unknown-action.json":                   "unknown action",
	"request-interactive-get.json":                  "interactive",
	"request-login-not-interactive.json":            "interactive",
	"request-refresh-on-login.json":                 "refresh is only valid on get",
	"request-refresh-without-hash.json":             "exactly with refresh",
	"request-hash-without-refresh.json":             "exactly with refresh",
	"request-hash-uppercase.json":                   "lowercase hex",
	"request-challenge-without-refresh.json":        "only sent with refresh",
	"request-challenge-unknown-param.json":          `unknown field "error_uri"`,
	"request-challenge-value-too-long.json":         "challenge value over",
	"request-challenge-non-ascii.json":              "printable ASCII",
	"request-challenge-too-large.json":              "sum to over",
	"request-too-large.json":                        "request over",
	"request-resource-with-query.json":              "query",
	"request-resource-with-userinfo.json":           "userinfo",
	"request-resource-with-fragment.json":           "fragment",
	"request-resource-other-origin.json":            "not on the request's origin",
	"request-origin-no-port.json":                   "port",
	"request-origin-with-path.json":                 "scheme://host:port only",
	"request-origin-uppercase.json":                 "lowercase",
	"request-config-non-string.json":                "cannot unmarshal",
	"request-missing-client.json":                   "client",
	"request-missing-resource.json":                 "missing resource",
	"request-onboarding-bad-account.json":           "onboarding account must be",
}

func TestCredhelperInvalidFixturesRefused(t *testing.T) {
	fixtures := readCredhelperFixtures(t, "invalid")
	var names []string
	for name := range fixtures {
		names = append(names, name)
		if _, ok := credhelperInvalid[name]; !ok {
			t.Errorf("invalid fixture %s has no expected reason in credhelperInvalid", name)
		}
	}
	for name := range credhelperInvalid {
		if _, ok := fixtures[name]; !ok {
			t.Errorf("credhelperInvalid lists %s, which is not in testdata", name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		raw, want := fixtures[name], credhelperInvalid[name]
		t.Run(name, func(t *testing.T) {
			_, err := validateCredhelperFixture(raw)
			if err == nil {
				t.Fatal("invalid fixture accepted")
			}
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("refused for %q, want a reason containing %q", err, want)
			}
			if strings.Contains(err.Error(), "canary-") {
				t.Fatalf("refusal echoes a fixture token: %q", err)
			}
		})
	}
}

// TestCredhelperCredentialsParseWithLegacyParser pins the spec's promise that
// every v1 Credential is also a valid BEADS_HTTP_TOKEN_COMMAND output, so a v1
// helper keeps working when an older bd runs it through the command rung.
func TestCredhelperCredentialsParseWithLegacyParser(t *testing.T) {
	n := 0
	for name, raw := range readCredhelperFixtures(t, "valid") {
		f, err := validateCredhelperFixture(raw)
		if err != nil || f.kind != "Credential" {
			continue
		}
		n++
		t.Run(name, func(t *testing.T) {
			before := time.Now()
			tok, user, exp, err := parseCredential(raw)
			after := time.Now()
			if err != nil {
				t.Fatalf("legacy parseCredential refused a v1 Credential: %v", err)
			}
			if tok != f.credential.AccessToken {
				t.Fatal("legacy parser read a different token than access_token")
			}
			if user != "" {
				t.Fatalf("legacy parser read a username %q from a v1 Credential", user)
			}
			switch {
			case f.credential.ExpirationTimestamp != "":
				if !exp.Equal(f.expiry) {
					t.Fatalf("legacy expiry %v, want %v", exp, f.expiry)
				}
			case f.credential.ExpiresIn != nil:
				d := time.Duration(*f.credential.ExpiresIn) * time.Second
				if exp.Before(before.Add(d)) || exp.After(after.Add(d)) {
					t.Fatalf("legacy expiry %v not %v from now", exp, d)
				}
			default:
				if !exp.IsZero() {
					t.Fatalf("legacy expiry %v for a Credential without one", exp)
				}
			}
		})
	}
	if n == 0 {
		t.Fatal("no valid Credential fixtures")
	}
}
