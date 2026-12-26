package httpclient

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/creds"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// The rungs of the default bearer ladder, as bd auth status names them. The
// spellings are part of its --json schema.
const (
	RungEnvToken        = "env_token"
	RungEnvCommand      = "env_command"
	RungCredentialsFile = "credentials_file"
	// RungNone is LadderStatus.Active when no rung supplies a credential: no
	// Authorization header is sent.
	RungNone = "none"
)

// The states a rung can be in (RungStatus.State). Part of the --json schema.
const (
	// StateUnset: the env variable is unset or empty.
	StateUnset = "unset"
	// StateOtherServer: the env variable is scoped to another server.
	StateOtherServer = "other_server"
	// StateNotFound: the credentials file is missing or has no section for
	// this server.
	StateNotFound = "not_found"
	// StateNoCredential: the server's section exists but supplies nothing
	// (no method and no password).
	StateNoCredential = "no_credential" // #nosec G101 -- a state name, not a credential.
	// StateConfigured: the rung would supply a credential.
	StateConfigured = "configured"
	// StateError: the rung is configured but broken; the ladder fails closed
	// on it.
	StateError = "error"
)

// MechanismPassword is FileSectionStatus.Mechanism for a section's static
// bearer: no method, or an unsupported one with a password to fall back on.
const MechanismPassword = "password"

// Cache modes (CacheStatus.Mode).
const (
	// CacheProcess: cached inside one bd process only.
	CacheProcess = "process"
	// CacheDisk: shared across bd processes through bd's private dir.
	CacheDisk = "disk"
)

// LadderStatus is what the default bearer ladder would use for one server,
// found without running a token command, invoking a method or sending
// anything (bd auth status). It never holds a credential value: every field
// is a name, a path, a state or configuration a method declares non-secret.
type LadderStatus struct {
	// Origin is the server, scheme://host:port, the port spelled out as the
	// credentials file keys it.
	Origin string `json:"origin"`
	// Active is the rung that would supply the credential, or RungNone.
	Active string `json:"active"`
	// Rungs is every rung, highest first.
	Rungs []RungStatus `json:"rungs"`
	// Err is the active rung's configuration error: the ladder would fail
	// closed on it rather than fall through.
	Err error `json:"-"`
}

// RungStatus is one rung of a LadderStatus.
type RungStatus struct {
	Rung  string `json:"rung"`
	State string `json:"state"`
	// Shadowed marks a configured (or broken) rung below the active one: the
	// ladder never reaches it.
	Shadowed bool `json:"shadowed,omitempty"`
	// Variable and HostPattern are the env rungs' variable name and the
	// host[:port] its value is scoped to. The value itself is never read
	// into a status.
	Variable    string `json:"variable,omitempty"`
	HostPattern string `json:"host_pattern,omitempty"`
	// File is the credentials-file rung's section, when it has one.
	File *FileSectionStatus `json:"file,omitempty"`
	// Cache is what is known about a cached credential for this rung.
	Cache *CacheStatus `json:"cache,omitempty"`
	// Error is the rung's configuration error (StateError).
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// FileSectionStatus describes the credentials-file section for a server.
type FileSectionStatus struct {
	// Path is the credentials file read.
	Path string `json:"path"`
	// Section is the spelling that matched, without brackets; "" when the
	// file has none for this server. Spellings is every spelling looked up,
	// in order.
	Section   string   `json:"section,omitempty"`
	Spellings []string `json:"spellings"`
	// Method is the section's method key, "" when it has none, cut to 64
	// bytes (with "..." after a cut).
	Method string `json:"method,omitempty"`
	// MethodSupported reports whether this bd implements Method.
	MethodSupported bool `json:"method_supported,omitempty"`
	// Mechanism is what supplies the credential: MechanismPassword, or the
	// method's name.
	Mechanism string `json:"mechanism,omitempty"`
	// PasswordPresent reports a non-empty password key; PasswordIgnored that
	// a supported method makes this bd ignore it (older bd still reads it).
	PasswordPresent bool `json:"password_present,omitempty"`
	PasswordIgnored bool `json:"password_ignored,omitempty"`
	// AfterBOM marks a section without a method key that is not read
	// because it follows a UTF-8 byte-order mark (StateNoCredential).
	AfterBOM bool `json:"after_bom,omitempty"`
	// Details is the method's own non-secret configuration, in its order.
	Details []MethodDetail `json:"details,omitempty"`
}

// MethodDetail is one non-secret configuration item a method reports, such
// as a token endpoint, a client id, or the name of a secret's source.
type MethodDetail struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CacheStatus is what a rung or method knows about a cached credential.
type CacheStatus struct {
	Mode string `json:"mode"`
	// State is the method's own word for the cache ("hit", "miss",
	// "expired", "unknown").
	State string `json:"state,omitempty"`
	// Expires is a cached credential's expiry, when one is known.
	Expires *time.Time `json:"expires,omitempty"`
	Detail  string     `json:"detail,omitempty"`
}

// MethodStatus is a method's report for bd auth status.
type MethodStatus struct {
	Details  []MethodDetail
	Cache    *CacheStatus
	Warnings []string
	// Err is a configuration error the method would fail on; it names keys
	// and files, never a value.
	Err error
}

// SectionRequest is what a credentials-file method is handed: the section
// that selected it and the server the credential is for.
type SectionRequest struct {
	// Section is the server's section (its keys, the file, the spelling).
	Section *configfile.CredentialsSection
	// Where names the file and the section spellings for an error or a
	// warning ("the credentials file /p [host:443]"); never a value.
	Where string
	// Origin is the server's origin, scheme://host:port with the port
	// spelled out (the key the section is matched by).
	Origin string
	// Resource is the server's base URL, without userinfo.
	Resource *url.URL
	// Challenge is the server's parsed challenge when the method runs after
	// a 401 (BearerProvider.RefreshChallenge); nil otherwise, and nil after a
	// 401 that carried none.
	Challenge *wire.Challenge
	// Refresh is true when the method runs after a 401 (Refresh or
	// RefreshChallenge), so it should not hand back a token it already
	// knows was refused.
	Refresh bool
	// RefusedSHA256 is the lower-case hex SHA-256 of the bearer the server
	// refused, when the 401 says which (RefreshChallenge); "" otherwise. The
	// token itself is never handed over.
	RefusedSHA256 string
}

// SectionMethod is a built-in credentials-file method, selected by the
// section's method key (design R1). Resolve supplies the credential: a
// method that is selected must either return one or an error (ok false with
// no error is reported as an error). Describe reports, without network IO,
// minting or running anything, the configuration and cache state bd auth
// status shows. Neither ever puts a secret in text. method = client_credentials
// and method = helper (helper_method.go) register here.
//
// A credential's Expiry is the end of its reuse window: BearerProvider sends
// it right up to that instant, judged by ccNow, with no creds.ExpirySkew
// margin, and resolves it again after. A method whose token reports a real
// expiry must subtract its own margin before returning it.
type SectionMethod interface {
	Resolve(ctx context.Context, req SectionRequest) (creds.Credential, bool, error)
	Describe(req SectionRequest) MethodStatus
}

// SectionInvalidator is the optional half of a SectionMethod that caches
// what it resolves: after a 401, InvalidateIf drops the cached credential
// only if it is still refused (compare and invalidate, as creds.Invalidator).
type SectionInvalidator interface {
	InvalidateIf(ctx context.Context, req SectionRequest, refused string)
}

// SectionLogout is the optional half of a SectionMethod that keeps tokens
// beyond one process (the client_credentials disk cache): Logout forgets the
// section's tokens, every one this section's configuration made whatever
// secret it used, and reports how many stored entries it deleted. It reads
// no secret and contacts no server.
type SectionLogout interface {
	Logout(ctx context.Context, req SectionRequest) (removed int, err error)
}

// sectionMethods maps a method name to its implementation.
var sectionMethods = map[string]SectionMethod{}

// LadderStatusFor reports what the default ladder (defaultLadder) would use
// for base. Like the ladder, it reads the env rungs and the credentials file
// afresh; unlike it, it never runs the token command or a method.
func LadderStatusFor(base *url.URL) LadderStatus {
	st := LadderStatus{Active: RungNone}
	st.Origin = Origin(base)
	st.Rungs = []RungStatus{
		envRungStatus(RungEnvToken, TokenEnv, "token", base),
		envRungStatus(RungEnvCommand, TokenCommandEnv, "command", base),
		fileRungStatus(base),
	}
	for i := range st.Rungs {
		r := &st.Rungs[i]
		if r.State != StateConfigured && r.State != StateError {
			continue
		}
		if st.Active != RungNone {
			r.Shadowed = true
			continue
		}
		st.Active = r.Rung
		if r.State == StateError {
			st.Err = fmt.Errorf("%s", r.Error)
		}
	}
	return st
}

// Origin is base's origin, normalised: scheme://host:port with the scheme
// and host lower-cased, an internationalized host in its ASCII (IDNA) form,
// and the port spelled out. "" for a nil base.
func Origin(base *url.URL) string {
	if base == nil {
		return ""
	}
	host, _, err := splitCAHostPort(base.Host, base.Scheme)
	if err != nil || host == "" {
		host = strings.ToLower(base.Hostname())
	}
	return strings.ToLower(base.Scheme) + "://" + joinHostPort(host, endpointPort(base))
}

func joinHostPort(host string, port int) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + strconv.Itoa(port)
	}
	return host + ":" + strconv.Itoa(port)
}

func envRungStatus(rung, name, what string, base *url.URL) RungStatus {
	r := RungStatus{Rung: rung, Variable: name, State: StateUnset}
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return r
	}
	pattern, _, err := parseScopedEnv(raw, what)
	if err != nil {
		r.State, r.Error = StateError, name+": "+err.Error()
		return r
	}
	matches, err := caHostMatches(pattern, Target{BaseURL: base})
	switch {
	case err != nil:
		r.State, r.Error = StateError, name+": "+err.Error()
	case !matches:
		// The pattern is not shown: a bare token containing "=" (base64
		// padding) parses as pattern=value, so the "pattern" can be most of
		// the token. Only a pattern that names this server is shown.
		r.State = StateOtherServer
		if !hostnameLike(pattern) {
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s: the text before the first \"=\" is not a host name; if it holds a bare token, prefix it with the server: host[:port]=<%s> (the value is not shown)", name, what))
		}
	default:
		r.HostPattern = pattern
		r.State = StateConfigured
		if rung == RungEnvCommand {
			r.Cache = &CacheStatus{
				Mode:   CacheProcess,
				State:  "unknown",
				Detail: "the command runs on first use in each bd process and its token is reused until it expires; bd auth status does not run it",
			}
		}
	}
	return r
}

// hostnameLike reports whether a host pattern looks like a host: it has a
// dot, is an IP literal, or is one lower-case DNS label (localhost, a short
// intranet name). Anything else (upper case, "+", "/", "_") is more likely
// the front of a bare token that contains "=". It is advice for a warning,
// not a decision.
func hostnameLike(pattern string) bool {
	host, _, err := splitCAHostPort(pattern, "")
	if err != nil {
		return false
	}
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if strings.Contains(host, ".") || net.ParseIP(host) != nil {
		return true
	}
	// One label: judged as written (the host above is case-folded).
	label, _, _ := strings.Cut(strings.TrimSpace(pattern), ":")
	if label == "" || len(label) > 63 {
		return false
	}
	for _, r := range label {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func fileRungStatus(base *url.URL) RungStatus {
	r := RungStatus{Rung: RungCredentialsFile, State: StateNotFound}
	src := newCredentialsFileTokenSource(base, nil)
	if src.Host == "" || src.Port <= 0 {
		return r
	}
	path := configfile.CredentialsFilePath()
	f := &FileSectionStatus{Path: path, Spellings: configfile.CredentialsSectionKeys(src.Host, src.Port)}
	r.File = f
	if path == "" {
		return r
	}
	if w := configfile.CredentialsFilePermissionWarning(path); w != "" {
		r.Warnings = append(r.Warnings, w)
	}
	sec, err := configfile.ReadCredentialsSection(src.Host, src.Port)
	if err != nil {
		r.State, r.Error = StateError, err.Error()
		return r
	}
	if sec == nil {
		// A section with keys but no password (and no method) supplies
		// nothing, but it is there.
		if name, afterBOM := configfile.CredentialsSectionPresent(src.Host, src.Port); name != "" {
			f.Section, f.AfterBOM, r.State = name, afterBOM, StateNoCredential
			if afterBOM {
				r.Warnings = append(r.Warnings, fmt.Sprintf("%s: the section is not read: it follows a UTF-8 byte-order mark at the start of the file, which bd does not read past for a section without a method key; save the file without the byte-order mark", src.sectionLabel()))
			}
		}
		return r
	}
	f.Section = sec.Name
	req := src.request(sec)
	plan := planSection(sec, req.Where)
	f.Method, f.MethodSupported, f.Mechanism = boundMethodName(plan.method), plan.impl != nil, plan.mechanism
	f.PasswordPresent = plan.password != ""
	f.PasswordIgnored = plan.impl != nil && f.PasswordPresent
	if plan.warning != "" {
		r.Warnings = append(r.Warnings, plan.warning)
	}
	switch {
	case plan.err != nil:
		r.State, r.Error = StateError, plan.err.Error()
	case plan.impl != nil:
		ms := plan.impl.Describe(req)
		f.Details, r.Cache = ms.Details, ms.Cache
		r.Warnings = append(r.Warnings, ms.Warnings...)
		r.State = StateConfigured
		if ms.Err != nil {
			r.State, r.Error = StateError, ms.Err.Error()
		}
	case plan.mechanism == MechanismPassword:
		r.State = StateConfigured
	default:
		r.State = StateNoCredential
	}
	return r
}

// sectionPlan is what the file rung does with a section (design R1), shared
// by the ladder (credentialsFileTokenSource.Resolve) and bd auth status so
// the two cannot disagree.
type sectionPlan struct {
	method    string
	impl      SectionMethod // the supported method, or nil
	password  string        // trimmed; never shown
	mechanism string        // MechanismPassword, the method's name, or "" (nothing)
	warning   string        // for bd auth status; no "Warning:" prefix, no newline
	err       error         // a configuration error; fail closed
}

func planSection(sec *configfile.CredentialsSection, where string) sectionPlan {
	p := sectionPlan{password: strings.TrimSpace(sec.Keys["password"])}
	method, hasMethod := sec.Keys["method"]
	if !hasMethod {
		if p.password != "" {
			p.mechanism = MechanismPassword
		}
		return p
	}
	p.method = method
	if impl, ok := sectionMethods[method]; ok {
		p.impl, p.mechanism = impl, method
		if p.password != "" {
			p.warning = fmt.Sprintf("%s: the password key is ignored because the section sets method %s (older bd still reads it).", where, methodLabel(method))
		}
		return p
	}
	// Unknown method: a hard error, unless the section also has a password,
	// which older bd reads: then use it and warn once.
	if p.password == "" {
		p.err = fmt.Errorf("%s: method %s is not supported by this bd", where, methodLabel(method))
		return p
	}
	p.mechanism = MechanismPassword
	p.warning = fmt.Sprintf("%s: method %s is not supported by this bd; using the section's password instead.", where, methodLabel(method))
	return p
}

// PlaintextRefused reports whether a credential would be refused for target
// before it is sent: target is plain http to a host that is not loopback,
// and neither Target.AllowInsecureCredential nor BEADS_HTTP_ALLOW_INSECURE
// allows it (guardInsecureCredential).
func PlaintextRefused(target Target) bool {
	// The guard's own decision, so the two cannot drift.
	_, refused := guardInsecureCredential(target, &BearerProvider{}, target.AllowInsecureCredential, true).(*insecureCredentialGuard)
	return refused
}

// Token returns the credential the ladder resolves for this provider's
// server, running the token command or a method if that is the rung that
// supplies it, and "" when no rung does (bd auth token). It is the token
// Authorize would send; the caller must treat it as the secret it is.
func (p *BearerProvider) Token(ctx context.Context) (string, error) {
	tok, _, err := p.current(ctx)
	return tok, err
}
