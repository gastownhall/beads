package creds

// Conformance fixtures for the credential helper protocol beads.credential/v1
// (engdocs/design/credential-helper-v1.md). The protocol is not implemented
// yet; these tests pin the fixtures to the spec, and pin the promise that a v1
// Credential is also a valid BEADS_HTTP_TOKEN_COMMAND output for the legacy
// parser in command.go.
//
// The mirror types below are decoded strictly (unknown fields refused) so a
// typo in a fixture fails here. bd itself ignores unknown response fields, as
// the spec's additive-field rule requires; strictness is a property of this
// conformance check, not of the protocol reader.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"
)

const (
	credhelperAPIVersion        = "beads.credential/v1"
	credhelperChallengeValueMax = 256
	credhelperChallengeMax      = 1024
	credhelperFixtureDir        = "testdata/credhelper"
)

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
	APIVersion  string               `json:"apiVersion"`
	Kind        string               `json:"kind"`
	Action      string               `json:"action"`
	Resource    string               `json:"resource"`
	Origin      string               `json:"origin"`
	Interactive *bool                `json:"interactive"`
	Refresh     *bool                `json:"refresh"`
	Challenge   *credhelperChallenge `json:"challenge,omitempty"`
	Config      map[string]string    `json:"config,omitempty"`
	Client      *credhelperClient    `json:"client"`
}

type credhelperCredential struct {
	APIVersion          string `json:"apiVersion"`
	Kind                string `json:"kind"`
	AccessToken         string `json:"access_token"` //nolint:gosec // G117: protocol field name (wire format), not an embedded secret
	TokenType           string `json:"token_type,omitempty"`
	ExpirationTimestamp string `json:"expirationTimestamp,omitempty"`
	ExpiresIn           *int64 `json:"expires_in,omitempty"`
	Scope               string `json:"scope,omitempty"`
	Subject             string `json:"subject,omitempty"`
}

type credhelperStatus struct {
	APIVersion          string `json:"apiVersion"`
	Kind                string `json:"kind"`
	Subject             string `json:"subject,omitempty"`
	ExpirationTimestamp string `json:"expirationTimestamp,omitempty"`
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

func validateCredhelperFixture(raw []byte) (credhelperFixture, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return credhelperFixture{}, errors.New("not a JSON object")
	}
	var h credhelperHeader
	if err := json.Unmarshal(firstJSONValue(trimmed), &h); err != nil {
		return credhelperFixture{}, fmt.Errorf("header: %w", err)
	}
	if h.APIVersion == "" {
		return credhelperFixture{}, errors.New("missing apiVersion")
	}
	if h.APIVersion != credhelperAPIVersion {
		return credhelperFixture{}, fmt.Errorf("apiVersion %q is not %q", h.APIVersion, credhelperAPIVersion)
	}
	switch h.Kind {
	case "":
		return credhelperFixture{}, errors.New("missing kind")
	case "CredentialRequest":
		var r credhelperRequest
		if err := decodeStrict(trimmed, &r); err != nil {
			return credhelperFixture{}, err
		}
		return credhelperFixture{kind: h.Kind, action: r.Action}, validateCredhelperRequest(r)
	case "Credential":
		var c credhelperCredential
		if err := decodeStrict(trimmed, &c); err != nil {
			return credhelperFixture{}, err
		}
		exp, err := validateCredhelperCredential(c)
		return credhelperFixture{kind: h.Kind, credential: &c, expiry: exp}, err
	case "Status":
		var s credhelperStatus
		if err := decodeStrict(trimmed, &s); err != nil {
			return credhelperFixture{}, err
		}
		if _, err := parseCredhelperTimestamp(s.ExpirationTimestamp); err != nil {
			return credhelperFixture{}, err
		}
		return credhelperFixture{kind: h.Kind}, nil
	case "CredentialError":
		var e credhelperError
		if err := decodeStrict(trimmed, &e); err != nil {
			return credhelperFixture{}, err
		}
		return credhelperFixture{kind: h.Kind}, validateCredhelperError(e)
	default:
		return credhelperFixture{}, fmt.Errorf("unknown kind %q", h.Kind)
	}
}

// firstJSONValue returns the first JSON value of raw (or raw itself when it
// does not decode), so the header read does not trip over trailing data that
// decodeStrict reports with a clearer message.
func firstJSONValue(raw []byte) []byte {
	var m json.RawMessage
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&m); err != nil {
		return raw
	}
	return m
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
	if r.Client == nil || r.Client.Name == "" || r.Client.Version == "" {
		return errors.New("missing client name or version")
	}
	if err := validateCredhelperOrigin(r.Origin); err != nil {
		return err
	}
	if err := validateCredhelperResource(r.Resource, r.Origin); err != nil {
		return err
	}
	if r.Challenge != nil {
		if !*r.Refresh {
			return errors.New("challenge is only sent with refresh")
		}
		return validateCredhelperChallenge(*r.Challenge)
	}
	return nil
}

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
	got := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Hostname())
	if strings.Contains(u.Hostname(), ":") {
		got = strings.ToLower(u.Scheme) + "://[" + strings.ToLower(u.Hostname()) + "]"
	}
	if got+":"+port != origin {
		return errors.New("resource is not on the request's origin")
	}
	return nil
}

func validateCredhelperChallenge(c credhelperChallenge) error {
	if c.Scheme == "" {
		return errors.New("challenge without scheme")
	}
	for _, v := range []string{c.Scheme, c.Realm, c.Error, c.Scope, c.ResourceMetadata} {
		if len(v) > credhelperChallengeValueMax {
			return fmt.Errorf("challenge value over %d bytes", credhelperChallengeValueMax)
		}
	}
	enc, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if len(enc) > credhelperChallengeMax {
		return fmt.Errorf("challenge over %d bytes encoded", credhelperChallengeMax)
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
	if c.ExpiresIn != nil && *c.ExpiresIn <= 0 {
		return time.Time{}, errors.New("expires_in must be a positive integer")
	}
	return parseCredhelperTimestamp(c.ExpirationTimestamp)
}

func parseCredhelperTimestamp(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, errors.New("expirationTimestamp is not RFC 3339 with a time zone")
	}
	return t, nil
}

func validateCredhelperError(e credhelperError) error {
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
			if v == "" {
				return errors.New("empty entry in supported")
			}
		}
	} else if e.Supported != nil {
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
			seen[f.kind] = true
			if f.action != "" {
				seen[f.kind+"/"+f.action] = true
			}
		})
	}
	for _, want := range []string{
		"CredentialRequest/get", "CredentialRequest/login", "CredentialRequest/logout",
		"Credential", "Status", "CredentialError",
	} {
		if !seen[want] {
			t.Errorf("no valid fixture covers %s", want)
		}
	}
	// One valid CredentialError per code.
	codes := map[string]bool{}
	for name, raw := range readCredhelperFixtures(t, "valid") {
		var e credhelperError
		if strings.HasPrefix(name, "error-") && json.Unmarshal(raw, &e) == nil {
			codes[e.Error] = true
		}
	}
	for code := range credhelperErrorCodes {
		if !codes[code] {
			t.Errorf("no valid CredentialError fixture for %s", code)
		}
	}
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

// credhelperInvalid lists every fixture in testdata/credhelper/invalid with a
// substring of the reason it must be refused for.
var credhelperInvalid = map[string]string{
	"array.json":                                  "not a JSON object",
	"not-json.json":                               "not a JSON object",
	"trailing-data.json":                          "trailing data",
	"credential-missing-access-token.json":        "missing access_token",
	"credential-empty-access-token.json":          "missing access_token",
	"credential-whitespace-access-token.json":     "whitespace",
	"credential-dpop-token-type.json":             "not Bearer",
	"credential-mac-token-type.json":              "not Bearer",
	"credential-bad-expiration.json":              "RFC 3339",
	"credential-expiration-no-zone.json":          "RFC 3339",
	"credential-zero-expires-in.json":             "positive integer",
	"credential-string-expires-in.json":           "cannot unmarshal",
	"credential-missing-apiversion.json":          "missing apiVersion",
	"credential-wrong-apiversion.json":            "apiVersion",
	"credential-missing-kind.json":                "missing kind",
	"credential-unknown-kind.json":                "unknown kind",
	"credential-legacy-token-field.json":          `unknown field "token"`,
	"status-with-access-token.json":               `unknown field "access_token"`,
	"status-bad-expiration.json":                  "RFC 3339",
	"error-missing-code.json":                     "missing error",
	"error-unknown-code.json":                     "unknown error code",
	"error-unsupported-version-no-supported.json": "without supported",
	"error-supported-on-other-code.json":          "only sent with unsupported_version",
	"request-missing-action.json":                 "missing action",
	"request-unknown-action.json":                 "unknown action",
	"request-interactive-get.json":                "interactive",
	"request-login-not-interactive.json":          "interactive",
	"request-refresh-on-login.json":               "refresh is only valid on get",
	"request-challenge-without-refresh.json":      "only sent with refresh",
	"request-challenge-unknown-param.json":        `unknown field "error_uri"`,
	"request-challenge-value-too-long.json":       "challenge value over",
	"request-challenge-too-large.json":            "encoded",
	"request-resource-with-query.json":            "query",
	"request-resource-with-userinfo.json":         "userinfo",
	"request-resource-with-fragment.json":         "fragment",
	"request-resource-other-origin.json":          "not on the request's origin",
	"request-origin-no-port.json":                 "port",
	"request-origin-with-path.json":               "scheme://host:port only",
	"request-origin-uppercase.json":               "lowercase",
	"request-config-non-string.json":              "cannot unmarshal",
	"request-missing-client.json":                 "client",
	"request-missing-resource.json":               "missing resource",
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
