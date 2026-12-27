package credhelper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/creds"
)

// ExecutablePrefix is what a helper name is looked up under on PATH.
const ExecutablePrefix = "bd-credential-"

// ConfigKeyPrefix marks a section key passed to the helper in config.
const ConfigKeyPrefix = "helper."

// nameRE compiles on first use (see timestampRE).
var nameRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`) })

// Config is a `method = helper` section after its keys were checked.
type Config struct {
	// Onboarding, when set, sends the new-endpoint login extension and
	// requires its acknowledgement on every success reply, logout's
	// included: the request's resource and onboarding account echoed
	// exactly.
	Onboarding *Onboarding
	// Where names the file and the section for an error; never a value.
	Where string
	// Helper is the helper key's value: a name or an absolute path.
	Helper string
	// Keys is every helper.<key> entry, the prefix removed. Configuration,
	// not secrets, by the spec's rule.
	Keys map[string]string
	// PasswordPresent reports a password key, which this bd ignores.
	PasswordPresent bool
}

// ParseSection checks a credentials-file section that selects
// `method = helper`: it may hold only method, helper, helper.<key> and
// password (ignored, kept for older bd). Any other key, a key set twice, or
// a key that is not all lower case is refused. Errors name the section and
// the key, never a value.
func ParseSection(where string, keys map[string]string, duplicates, caseVariants []string) (Config, error) {
	cfg := Config{Where: where, Keys: map[string]string{}}
	if len(caseVariants) > 0 {
		return Config{}, fmt.Errorf("%s: key %s is not lower case; key names are case-sensitive (method = helper allows method, helper, helper.<key> and password)", where, quoteKeys(caseVariants))
	}
	if len(duplicates) > 0 {
		return Config{}, fmt.Errorf("%s: key %s is set more than once", where, quoteKeys(duplicates))
	}
	var unknown []string
	for k, v := range keys {
		switch {
		case k == "method":
		case k == "helper":
			cfg.Helper = v
		case k == "password":
			cfg.PasswordPresent = strings.TrimSpace(v) != ""
		case strings.HasPrefix(k, ConfigKeyPrefix) && len(k) > len(ConfigKeyPrefix):
			cfg.Keys[strings.TrimPrefix(k, ConfigKeyPrefix)] = v
		default:
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return Config{}, fmt.Errorf("%s: unknown key %s for method = helper (allowed: method, helper, helper.<key>, password)", where, quoteKeys(unknown))
	}
	if cfg.Helper == "" {
		return Config{}, fmt.Errorf("%s: method = helper needs a helper key (a name, looked up as %s<name> on PATH, or an absolute path)", where, ExecutablePrefix)
	}
	if err := checkHelperValue(cfg.Helper); err != nil {
		return Config{}, fmt.Errorf("%s: %w", where, err)
	}
	return cfg, nil
}

func quoteKeys(keys []string) string {
	q := make([]string, len(keys))
	for i, k := range keys {
		q[i] = quoteName(k)
	}
	return strings.Join(q, ", ")
}

// checkHelperValue applies the name-or-absolute-path rule without looking
// anything up.
func checkHelperValue(v string) error {
	if filepath.IsAbs(v) {
		return nil
	}
	if nameRE().MatchString(v) {
		return nil
	}
	if strings.ContainsAny(v, `/\`) {
		return errors.New("the helper key is a relative path; use a name (looked up on PATH) or an absolute path")
	}
	return fmt.Errorf("the helper key is not a valid helper name (lower-case letters, digits and '-', at most 63, starting with a letter or digit) or an absolute path")
}

// Name is the helper's display name: the configured name, or the path's
// base name.
func (c Config) Name() string {
	if filepath.IsAbs(c.Helper) {
		return filepath.Base(c.Helper)
	}
	return c.Helper
}

// lookPath is exec.LookPath, a variable so a test can count lookups.
var lookPath = exec.LookPath

// Executable resolves the helper to an absolute path. A name is looked up
// as bd-credential-<name> on PATH (PATHEXT applies on Windows); a result
// relative to the working directory is refused, Go's exec.ErrDot and any
// result that is not absolute alike, so an empty or relative PATH entry can
// never pick a helper out of the working directory.
func (c Config) Executable() (string, error) {
	if err := checkHelperValue(c.Helper); err != nil {
		return "", fmt.Errorf("%s: %w", c.Where, err)
	}
	if filepath.IsAbs(c.Helper) {
		if _, err := os.Stat(c.Helper); err != nil {
			return "", fmt.Errorf("%s: helper %s: %w", c.Where, c.Helper, errors.Unwrap(err))
		}
		return c.Helper, nil
	}
	exe := ExecutablePrefix + c.Helper
	path, err := lookPath(exe)
	switch {
	case errors.Is(err, exec.ErrDot):
		return "", fmt.Errorf("%s: %s resolves only relative to the current directory through PATH; bd refuses that (use an absolute PATH entry or an absolute helper path)", c.Where, exe)
	case err != nil:
		return "", fmt.Errorf("%s: %s was not found on PATH", c.Where, exe)
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("%s: %s resolves to a relative path through PATH; bd refuses that (use an absolute PATH entry or an absolute helper path)", c.Where, exe)
	}
	return path, nil
}

// digest is the config's cache-key component: the sorted key=value pairs,
// hashed, so two sections with different configuration never share a token.
func (c Config) digest() string {
	keys := make([]string, 0, len(c.Keys))
	for k := range c.Keys {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	if c.Onboarding != nil {
		// The onboarding account is not in config, so it enters the key
		// here: two accounts onboarding one endpoint never share a token.
		fmt.Fprintf(h, "new-login\x00%d:%s\n", len(c.Onboarding.Account), c.Onboarding.Account)
	}
	for _, k := range keys {
		fmt.Fprintf(h, "%d:%s=%d:%s\n", len(k), k, len(c.Keys[k]), c.Keys[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Target is what a credential is for.
type Target struct {
	// Origin is scheme://host:port, normalised, the port spelled out.
	Origin string
	// Resource is the workspace target URL, no userinfo, query or fragment.
	Resource string
	// Refresh is set on the walk after a 401. A refresh call is made only
	// when RefusedSHA256 is set too: without it, the cached token (or a
	// plain get) answers.
	Refresh bool
	// RefusedSHA256 is the lower-case hex SHA-256 of the refused token.
	RefusedSHA256 string
	// Challenge is the filtered challenge of that 401, or nil.
	Challenge *Challenge
}

// secretEnvNames lists the variables every client_secret_env key in the
// credentials file names. A variable so a test can stub the file.
var secretEnvNames = func() []string { return configfile.CredentialsFileKeyValues("client_secret_env") }

// isDotenvKey reports a variable bd imported from a project .beads/.env.
var isDotenvKey = config.IsDotenvKey

// scrubEnv returns environ without every BEADS_* and BD_* variable, every
// variable a project .beads/.env may set (creds.AllowedProjectEnvKey),
// every variable bd imported from one, and every variable a credentials-file
// client_secret_env names; then appends the request, last. Names compare
// case-insensitively, as Windows does.
func scrubEnv(environ []string, req []byte) []string {
	secrets := map[string]bool{}
	for _, n := range secretEnvNames() {
		secrets[strings.ToUpper(n)] = true
	}
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			// Windows keeps per-drive cwd entries as "=C:=C:\..."; pass them.
			if strings.HasPrefix(kv, "=") {
				out = append(out, kv)
			}
			continue
		}
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "BEADS_") || strings.HasPrefix(upper, "BD_") {
			continue
		}
		if allowed, _ := creds.AllowedProjectEnvKey(name); allowed {
			continue
		}
		if secrets[upper] || isDotenvKey(name) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, RequestEnv+"="+string(req))
}

// Error is a helper failure. It names the helper and the origin, never a
// token; Description and Stderr are helper text, sanitized.
type Error struct {
	Helper, Origin, Action string
	// Code is the helper's CredentialError code, or "" for a protocol or
	// run failure.
	Code               string
	Description        string
	Stderr             string
	suppressDiagnostic bool
	Err                error
}

// Diagnostic returns bounded helper text for the terminal. Suppress it
// when a failed helper also wrote an unexpected or malformed payload.
func (e *Error) Diagnostic() string {
	if e.suppressDiagnostic {
		return ""
	}
	return Sanitize(e.Stderr)
}

func (e *Error) Error() string {
	var msg string
	switch e.Code {
	case CodeInteractionRequired:
		// bd auth login <origin> runs the helper's login action.
		msg = fmt.Sprintf("not logged in to %s: run `bd auth login %s`", e.Origin, e.Origin)
		if e.Description != "" {
			msg += " (helper " + e.Helper + ": " + e.Description + ")"
		}
	case CodeUnsupportedAction:
		msg = fmt.Sprintf("helper %s does not support %s", e.Helper, e.Action)
	case "":
		msg = fmt.Sprintf("credential helper %s for %s: %s", e.Helper, e.Origin, e.Err)
	default:
		msg = fmt.Sprintf("credential helper %s for %s: %s", e.Helper, e.Origin, e.Code)
		if e.Description != "" {
			msg += ": " + e.Description
		} else if e.Err != nil {
			msg += ": " + e.Err.Error()
		}
	}
	if e.Stderr != "" && e.Code == "" {
		msg += " (stderr: " + e.Stderr + ")"
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// Token is a credential a helper supplied.
type Token struct {
	Provider ProviderInfo
	Value    string
	Expires  time.Time // zero: none reported (cached for 60 s)
	Subject  string    // sanitized, for display only
	// ReuseUntil is when bd's process cache stops handing this token out:
	// the reported expiry minus the skew, or the default lifetime after the
	// run. A holder that keeps the token (BearerProvider) resolves again from
	// then, so a long-lived process does not send it past its expiry.
	ReuseUntil time.Time
}

// Session is what login or logout reported.
type Session struct {
	Provider ProviderInfo
	Subject  string
	Expires  time.Time
}

// call runs one helper action with version negotiation.
func call(ctx context.Context, cfg Config, exe string, t Target, action string, now func() time.Time) (response, error) {
	fail := func(code, desc, stderr string, err error) error {
		return &Error{Helper: cfg.Name(), Origin: t.Origin, Action: action, Code: code, Description: desc, Stderr: stderr, Err: err}
	}
	version := negotiated(exe)
	tried := map[string]bool{}
	for {
		tried[version] = true
		req := request{
			APIVersion:  version,
			Kind:        kindRequest,
			Action:      action,
			Resource:    t.Resource,
			Origin:      t.Origin,
			Interactive: action == ActionLogin,
			Client:      client{Name: "bd", Version: ClientVersion},
		}
		if len(cfg.Keys) > 0 {
			req.Config = cfg.Keys
		}
		req.Onboarding = cfg.Onboarding
		if action == ActionGet && t.Refresh && t.RefusedSHA256 != "" {
			req.Refresh, req.RefusedTokenSHA256, req.Challenge = true, t.RefusedSHA256, t.Challenge
		}
		body, err := encodeRequest(req, cfg.Where)
		if err != nil {
			return response{}, err
		}
		res := runHelper(ctx, exe, action, scrubEnv(os.Environ(), body))
		runFailure := func() error {
			return &Error{
				Helper: cfg.Name(), Origin: t.Origin, Action: action,
				Stderr: res.stderr, Err: res.exit,
				suppressDiagnostic: len(res.stdout) > 0 || errors.Is(res.exit, errStdoutTooLarge),
			}
		}
		if errors.Is(res.exit, errStdoutTooLarge) {
			return response{}, runFailure()
		}
		resp, perr := parseResponse(res.stdout, version, now())
		if res.exit != nil {
			// A failure: only a well-formed CredentialError on stdout is read.
			if perr != nil || resp.kind != kindError {
				return response{}, runFailure()
			}
		} else {
			if perr != nil {
				return response{}, fail("", "", "", perr)
			}
			if resp.kind == kindError {
				return response{}, fail("", "", "", protoErr("a CredentialError with exit status 0"))
			}
		}
		if resp.kind == kindError && resp.code == CodeUnsupportedVersion {
			next := newestCommon(resp.supported)
			if next == "" || tried[next] {
				return response{}, fail(CodeUnsupportedVersion, "", "", fmt.Errorf("bd speaks %s, the helper speaks %s", strings.Join(speaks, ", "), strings.Join(sanitizeAll(resp.supported), ", ")))
			}
			version = next
			continue
		}
		// Any other well-formed answer shows the helper speaks version.
		setNegotiated(exe, version)
		if resp.kind == kindError {
			return response{}, fail(resp.code, resp.description, res.stderr, nil)
		}
		want := kindCredential
		if action != ActionGet {
			want = kindStatus
		}
		if resp.kind != want {
			return response{}, fail("", "", "", protoErr("a %s does not answer %s", resp.kind, action))
		}
		if cfg.Onboarding != nil && !acknowledged(cfg.Onboarding, t, resp) {
			return response{}, fail("", "", "", protoErr("missing or mismatched onboarding acknowledgement"))
		}
		return resp, nil
	}
}

// acknowledged reports whether a success reply to an onboarding request
// acknowledges the extension: it echoes the request's resource and its
// onboarding account exactly. A resource echo alone is not enough; a helper
// may send one to any request.
func acknowledged(o *Onboarding, t Target, resp response) bool {
	return t.Resource != "" && resp.resource == t.Resource && o.Account != "" && resp.onboarding == o.Account
}

func sanitizeAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = Sanitize(s)
	}
	return out
}

// newestCommon is the newest version both bd and the helper speak.
func newestCommon(theirs []string) string {
	for _, v := range speaks {
		if slices.Contains(theirs, v) {
			return v
		}
	}
	return ""
}
